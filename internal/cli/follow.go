package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/crowdvm/crowdvm/internal/client"
)

// Running a command in a sandbox so that nothing between here and there can
// lose it: it always starts in the background under a key of its own, and
// the CLI follows its output from wherever it got to.

// patience is how long exec, push, new and the like wait for a server that
// does not answer (CROWDVM_PATIENCE overrides it, in seconds).
const patience = 10 * time.Minute

// silence: the sandbox sends something at least every 15 s, so a stream
// that is quiet for longer is dead (a var so tests can shorten it).
var silence = 45 * time.Second

// killBackstop: the sandbox ends a command by itself this long after its
// --timeout, in case the CLI cannot.
const killBackstop = 15

// infraError is a failure of CrowdVM while it ran a command: the command
// itself did not fail. exec and run exit with 125 for it.
type infraError struct {
	err error
	// next tells how to go on; empty: run it again.
	next string
}

func (e infraError) Error() string { return e.err.Error() }
func (e infraError) Unwrap() error { return e.err }

// infra marks err as CrowdVM's own failure, unless it is marked already or
// is the command's exit code.
func infra(err error) error {
	var ie infraError
	var ee exitError
	if err == nil || errors.As(err, &ie) || errors.As(err, &ee) {
		return err
	}
	return infraError{err: err}
}

func attachCommand(id string, pid int) string {
	return fmt.Sprintf("crowdvm exec %s --attach %d", id, pid)
}

// runCommand runs req in one of the exec modes and returns the exit code.
func (a *App) runCommand(ctx context.Context, c *client.Client, id string, req client.CommandRequest, detach, stream bool) (int, error) {
	if detach {
		req.TimeoutSeconds = 0
		st, err := c.StartCommand(ctx, id, req)
		if err != nil {
			return 0, startError(id, err)
		}
		return 0, a.result(st, func() {
			a.printf("%d\n", st.ProcessID)
			a.info("started process %d; this returns when it ends, with its exit code: crowdvm wait %s %d\n", st.ProcessID, id, st.ProcessID)
		})
	}
	_, code, err := a.runFollowed(ctx, c, id, req, stream)
	return code, err
}

// runFollowed is runCommand for a command that is not detached.
func (a *App) runFollowed(ctx context.Context, c *client.Client, id string, req client.CommandRequest, stream bool) (*remoteResult, int, error) {
	defer catchPipe()()
	if !a.jsonOut {
		res, err := a.runRemote(ctx, c, id, req, a.textFrames)
		if err != nil {
			return nil, 0, err
		}
		if res.TimedOut {
			fmt.Fprintf(a.Err, "crowdvm: command timed out after %ds (exit 124); --timeout 0 removes the limit\n", req.TimeoutSeconds)
		}
		return res, resultCode(res), nil
	}
	switch {
	case req.TimeoutSeconds <= 0 || req.TimeoutSeconds > 600: // the attach frames
		res, err := a.runRemote(ctx, c, id, req, func(f client.AttachFrame) error { return a.emit(f) })
		if err != nil {
			return nil, 0, err
		}
		if res.TimedOut {
			return res, 124, a.emit(map[string]any{"type": "exit", "processId": res.pid, "timedOut": true, "exitCode": 124})
		}
		return res, resultCode(res), a.emit(res.exit)
	case stream: // the frames of the API's stream mode
		res, err := a.runRemote(ctx, c, id, req, func(f client.AttachFrame) error {
			switch f.Type {
			case "attached":
				return a.emit(client.CommandFrame{Type: "started", CommandID: f.CommandID})
			case "stdout", "stderr":
				return a.emit(client.CommandFrame{Type: f.Type, Data: f.Data})
			}
			return nil
		})
		if err != nil {
			return nil, 0, err
		}
		return res, resultCode(res), a.emit(client.CommandFrame{Type: "exit", CommandID: res.CommandID, ExitCode: res.ExitCode, Signal: res.Signal,
			TimedOut: res.TimedOut, Success: client.ExitCode(res.ExitCode) == 0})
	}
	// --json: one object with everything, each stream cut at 8 MiB.
	res, err := a.collect(ctx, c, id, req)
	if err != nil {
		return nil, 0, err
	}
	return res, resultCode(res), a.emit(res.CommandResult)
}

// maxCollect is the API's limit per stream of a command result.
const maxCollect = 8 << 20

// collect runs req and returns its output in memory.
func (a *App) collect(ctx context.Context, c *client.Client, id string, req client.CommandRequest) (*remoteResult, error) {
	var out, errb strings.Builder
	var cut [2]bool
	add := func(b *strings.Builder, s string) bool {
		n := min(len(s), maxCollect-b.Len())
		b.WriteString(s[:n])
		return n < len(s)
	}
	res, err := a.runRemote(ctx, c, id, req, func(f client.AttachFrame) error {
		switch f.Type {
		case "stdout":
			cut[0] = add(&out, f.Data) || cut[0]
		case "stderr":
			cut[1] = add(&errb, f.Data) || cut[1]
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.Stdout, res.Stderr, res.StdoutTruncated, res.StderrTruncated = out.String(), errb.String(), cut[0], cut[1]
	return res, nil
}

// remote runs a command of the CLI's own, such as unpacking an archive.
// startWithin: how long to try when work would be lost (0: a minute).
func (a *App) remote(ctx context.Context, c *client.Client, id, command string, startWithin time.Duration) (*client.CommandResult, error) {
	res, err := a.collect(ctx, c, id, client.CommandRequest{Command: command, TimeoutSeconds: 600, StartWithin: startWithin})
	if err != nil {
		return nil, err
	}
	return &res.CommandResult, nil
}

type remoteResult struct {
	client.CommandResult
	pid  int
	exit client.AttachFrame
}

func resultCode(r *remoteResult) int {
	if r.TimedOut {
		return 124
	}
	return commandExitCode(r.ExitCode, r.Signal)
}

// runRemote runs req, hands its frames (all but heartbeats and the exit) to
// emit and returns how it ended. --timeout and Ctrl-C stop the command; a lost
// connection does not: the error then says how to go on.
func (a *App) runRemote(ctx context.Context, c *client.Client, id string, req client.CommandRequest, emit func(client.AttachFrame) error) (*remoteResult, error) {
	timeout := time.Duration(max(req.TimeoutSeconds, 0)) * time.Second
	req.TimeoutSeconds = 0
	if timeout > 0 {
		// The CLI enforces --timeout; the sandbox kills it a little later
		// in case the CLI dies first (kill -9, bugs-r9-opus 5).
		req.KillAfterSeconds = int(timeout/time.Second) + killBackstop
	}
	st, err := c.StartCommand(ctx, id, req)
	if err != nil {
		return nil, startError(id, err)
	}
	f := &follower{a: a, c: c, id: id, wake: req.Wake, pid: st.ProcessID, commandID: st.CommandID, sure: time.Now().Round(0), emit: emit}
	if err := f.attached(client.AttachFrame{Type: "attached", ProcessID: st.ProcessID, CommandID: st.CommandID}); err != nil {
		f.stop()
		return nil, err
	}
	fctx, cancel := ctx, context.CancelFunc(func() {})
	if timeout > 0 {
		fctx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	exit, err := f.follow(fctx)
	timedOut := false
	switch {
	case err == nil:
	case ctx.Err() == context.DeadlineExceeded: // of wait --until; its loop ends by itself
		return nil, ctx.Err()
	case ctx.Err() != nil:
		f.stop()
		return nil, ctx.Err()
	case fctx.Err() != nil:
		// Time is up. If the connection was away, the command may have
		// ended long ago: only what the sandbox says counts.
		stopped, serr := f.kill(ctx)
		if serr != nil {
			return nil, f.lost(serr)
		}
		timedOut = stopped.Signaled || stopped.Command != nil && stopped.Command.ExitCode == nil && stopped.Command.Status == "killed"
		if exit, err = f.follow(ctx); err != nil {
			if !timedOut {
				return nil, f.lost(err)
			}
			exit = &client.AttachFrame{Type: "exit"} // only its last output is missing
		}
	case client.Unreachable(err) || client.IsStatus(err, 401) || gone(err):
		return nil, f.lost(err)
	default:
		// The reader of the output is gone, or the sandbox refuses to be
		// followed: do not leave the command running unseen (bugs-r8-opus 5).
		f.stop()
		return nil, err
	}
	res := &remoteResult{pid: f.pid, exit: *exit, CommandResult: client.CommandResult{CommandID: firstNonEmpty(exit.CommandID, st.CommandID),
		ExitCode: exit.ExitCode, Signal: exit.Signal, OOMKilled: exit.OOMKilled, TimedOut: timedOut || exit.TimedOut,
		Cwd: exit.Cwd, StartedAt: exit.StartedAt, FinishedAt: exit.FinishedAt}}
	if exit.FinishedAt == "" && (a.jsonOut || timeout > 0 && exit.Signal == "SIGKILL") {
		// An older guest: its exit frame says neither when nor why.
		if s, err := f.status(ctx, 1); err == nil {
			res.OOMKilled, res.Cwd, res.StartedAt, res.FinishedAt = s.OOMKilled, s.Cwd, s.StartedAt, s.FinishedAt
			from, ok1 := parseTime(s.StartedAt)
			to, ok2 := parseTime(s.FinishedAt)
			if ok1 && ok2 && timeout > 0 && exit.Signal == "SIGKILL" && to.Sub(from) >= timeout+(killBackstop-1)*time.Second {
				res.TimedOut = true // the backstop, while the connection was away
			}
		}
	}
	return res, nil
}

// startError: err ended a start. Only one kind leaves open if it ran.
func startError(id string, err error) error {
	if client.IsCode(err, "start_unknown") {
		return infraError{err: err, next: "Look for it before you run it again: crowdvm history " + id}
	}
	return err
}

// attach follows a detached process from its start until it exits.
func (a *App) attach(ctx context.Context, c *client.Client, id string, pid int) (int, error) {
	defer catchPipe()()
	emit := a.textFrames
	if a.jsonOut {
		emit = func(f client.AttachFrame) error { return a.emit(f) }
	}
	f := &follower{a: a, c: c, id: id, pid: pid, emit: emit}
	exit, err := f.follow(ctx)
	if err != nil {
		if client.Unreachable(err) || client.IsStatus(err, 401) {
			err = f.lost(err)
		}
		return 0, err
	}
	if a.jsonOut {
		a.emit(exit)
	}
	if exit.TimedOut {
		return 124, nil
	}
	return commandExitCode(exit.ExitCode, exit.Signal), nil
}

// textFrames prints a command's output as it is.
func (a *App) textFrames(f client.AttachFrame) error {
	w := a.Out
	if f.Type == "stderr" {
		w = a.Err
	} else if f.Type != "stdout" {
		return nil
	}
	_, err := io.WriteString(w, f.Data)
	return err // bugs-r16-sonnet 8: the reader is gone
}

// follower reads a detached command's output, across as many streams as it
// takes.
type follower struct {
	a   *App
	c   *client.Client
	id  string
	pid int
	// commandID tells the command from a later one with the same process id:
	// they start over when the sandbox restarts. Empty until the sandbox said it.
	commandID string
	sure      time.Time // when the sandbox last said that pid is commandID (wall clock: this computer may sleep)
	emit      func(client.AttachFrame) error
	out, err  int64 // offsets of what was printed
	greeted   bool
	looked    time.Time // for a notice
	knew      bool      // of a notice when it began
	wake      bool      // a notice that came up meanwhile ends the wait (errMoves)
}

// is checks that the sandbox means our command by our process id.
func (f *follower) is(commandID string) error {
	if f.commandID == "" {
		f.commandID = commandID
	}
	if commandID != "" && commandID != f.commandID {
		return processLost("the sandbox restarted and process %d is another command now; what yours wrote until then: crowdvm history %s %s", f.pid, f.id, f.commandID)
	}
	f.sure = time.Now().Round(0)
	return nil
}

func (f *follower) status(ctx context.Context, tail int) (*client.CommandStatus, error) {
	st, err := f.c.CommandStatus(ctx, f.id, f.pid, &client.CommandStatusOptions{TailBytes: tail})
	if err != nil {
		return nil, err
	}
	return st, f.is(st.CommandID)
}

// kill stops our command, and no other that got its process id.
func (f *follower) kill(ctx context.Context) (*client.CommandStopResult, error) {
	if _, err := f.status(ctx, 1); err != nil {
		return nil, err
	}
	return f.c.StopCommand(ctx, f.id, f.pid)
}

// lost is the error for a command that runs on without us, if it does.
func (f *follower) lost(err error) error {
	if gone(err) || client.IsStatus(err, 404) {
		return err
	}
	what := "no connection to the sandbox"
	if client.IsStatus(err, 401) {
		what = "this login is no longer valid"
	}
	return infraError{err: fmt.Errorf("%s: %w", what, rootCause(err)),
		next: fmt.Sprintf("Your command was not stopped (process %d). Get its output and exit code with: %s", f.pid, attachCommand(f.id, f.pid))}
}

// attached hands the frame "attached" to emit the first time only.
func (f *follower) attached(fr client.AttachFrame) error {
	if f.greeted {
		return nil
	}
	f.greeted = true
	return f.emit(fr)
}

// stop ends the command because the user wants out; short, as they wait.
func (f *follower) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := f.kill(ctx); err != nil && !gone(err) && !client.IsStatus(err, 404) && !f.a.jsonOut {
		fmt.Fprintf(f.a.Err, "crowdvm: could not stop the command (%v); it runs on: crowdvm exec %s --kill %d\n", err, f.id, f.pid)
	}
}

// follow hands frames to emit until the command ends and returns its exit
// frame. It gives up only once nothing at all came from the sandbox for as
// long as the client has patience: a heartbeat is as good a sign of life as
// output.
func (f *follower) follow(ctx context.Context) (*client.AttachFrame, error) {
	heard := time.Now()
	for {
		opened := time.Now()
		st, err := f.c.AttachCommand(ctx, f.id, f.pid, f.out, f.err)
		if err != nil {
			return nil, err // the client was patient already
		}
		if f.looked.IsZero() {
			f.looked, f.knew = time.Now(), f.a.moves()
		}
		exit, frames, err := f.read(ctx, st)
		st.Close()
		switch {
		case exit != nil:
			return exit, nil
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil:
			return nil, err
		}
		if frames > 0 {
			heard = time.Now()
		} else if time.Since(heard) > max(f.c.Patience, time.Second) {
			return nil, fmt.Errorf("the output stream keeps ending: %w", io.ErrUnexpectedEOF)
		}
		if time.Since(opened) < time.Second { // no busy loop
			if err := sleepCtx(ctx, f.a.Poll); err != nil {
				return nil, err
			}
		}
	}
}

// read handles the frames of one stream. An error is one that a new stream
// would not cure.
func (f *follower) read(ctx context.Context, st *client.Stream[client.AttachFrame]) (exit *client.AttachFrame, frames int, err error) {
	quiet := time.AfterFunc(silence, func() { st.Close() })
	defer quiet.Stop()
	for ; ; frames++ {
		fr, err := st.Recv()
		if err != nil {
			return nil, frames, nil // cut
		}
		if err := f.look(ctx); err != nil {
			return nil, frames, err
		}
		quiet.Reset(silence)
		switch fr.Type {
		case "heartbeat":
			continue
		case "attached":
			if fr.CommandID != "" {
				err = f.is(fr.CommandID)
			} else if time.Since(f.sure) > time.Second { // guests up to 0.1.4 do not say it here; no restart is as quick as that
				_, err = f.status(ctx, 1)
			}
			if err != nil {
				return nil, frames, err
			}
			f.out, f.err = max(f.out, fr.StdoutOffset), max(f.err, fr.StderrOffset)
			if err := f.attached(fr); err != nil {
				return nil, frames, err
			}
			continue
		case "exit":
			if fr.Status == "lost" {
				return nil, frames, processLost("the sandbox restarted while process %d ran; the command is gone, not finished", f.pid)
			}
			if fr.OutputTruncated && !f.a.jsonOut {
				fmt.Fprintf(f.a.Err, "crowdvm: the command wrote more output than the sandbox keeps per stream; the rest was dropped\n")
			}
			if fr.ExitCode == nil && fr.Signal == "" && !fr.TimedOut {
				return nil, frames, &client.Error{Code: "exit_unknown", Message: "the command ended, but its exit code is unknown: the sandbox's agent restarted while it ran"}
			}
			return &fr, frames, nil
		case "error":
			return nil, frames, client.FrameError(fr.Error, fr.Message, false)
		}
		if err := f.emit(fr); err != nil {
			return nil, frames, err // our own output takes no more
		}
		off := &f.out
		switch fr.Type {
		case "stderr":
			off = &f.err
			fallthrough
		case "stdout":
			if fr.NextOffset > 0 {
				*off = fr.NextOffset
			} else {
				*off += int64(len(fr.Data))
			}
		case "reconnect":
			f.out, f.err = max(f.out, fr.StdoutOffset), max(f.err, fr.StderrOffset)
			return nil, frames + 1, nil
		}
	}
}

func processLost(format string, args ...any) error {
	return &client.Error{Code: "process_lost", Message: fmt.Sprintf(format, args...)}
}

// gone: err says that the command does not run any more, but not how it ended.
func gone(err error) bool {
	return client.IsCode(err, "process_lost") || client.IsCode(err, "exit_unknown")
}

func (a *App) onOutage(err error, d time.Duration) {
	if a.jsonOut {
		return
	}
	if err == nil {
		fmt.Fprintf(a.Err, "crowdvm: connected again after %s\n", shortDur(d))
		return
	}
	fmt.Fprintf(a.Err, "crowdvm: no answer (%v); trying again\n", rootCause(err))
}

// rootCause drops the method and URL net/http puts in front.
func rootCause(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
