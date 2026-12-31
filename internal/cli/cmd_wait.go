package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/crowdvm/crowdvm/internal/client"
)

// lastLook is how much longer than --timeout a wait may take to ask how things
// stand. Agents keep --timeout just below the limit of their own tools.
const lastLook = 5 * time.Second

// waitCmd replaces what agents did instead: `sleep 240`, then a look at the
// log, over and over. They did not use exec --attach for it because that prints
// all output again and cannot give up without a kill.
func (a *App) waitCmd() *cobra.Command {
	var timeout, lines int
	var until string
	cmd := &cobra.Command{
		Use:   "wait ID {PID... | --until COMMAND}",
		Short: "Wait until a background command ends or a check succeeds",
		Long: `Wait for commands started with 'exec --detach'. Returns the moment they end,
prints the last lines of their output and exits with their exit code (of the
first that failed). With --until it waits until a shell command in the sandbox
succeeds, for example until a file exists; the check runs there every second.
Use it instead of 'sleep' and a look at the log.
A process id counts until the sandbox restarts; then it can be another command's.
Waiting never stops a command: after --timeout seconds it exits with 124 and the
command runs on. Cut connections do not end the wait, but --timeout does.

If the machine owner gives notice during the wait, the CLI prints a warning
to stderr and exits early with 124. Finish or save work before the deadline.
A move keeps files and ends all processes. Without snapshots, the sandbox
and its files are erased.

125 = an error of CrowdVM.`,
		Example: `  pid=$(crowdvm exec bx_f7k2q9hd --detach --json=false "make test > test.log 2>&1")
  crowdvm wait bx_f7k2q9hd "$pid"
  crowdvm wait bx_f7k2q9hd "$pid" --timeout 540
  crowdvm wait bx_f7k2q9hd --until 'grep -q "Listening on" server.log'`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			defer func() { err = infra(err) }()
			a.rawOutput(cmd)
			var pids []int
			for _, s := range args[1:] {
				pid, err := strconv.Atoi(s)
				if err != nil || pid < 1 {
					return usagef("%q is no process id; `crowdvm exec ID --detach COMMAND` prints it, `crowdvm ps ID` lists them", s)
				}
				pids = append(pids, pid)
			}
			if len(pids) > 0 && until != "" {
				return usagef("wait for a process id or for --until, not both")
			}
			if len(pids) == 0 && until == "" {
				return usagef("wait for what? Give a process id or --until COMMAND")
			}
			c, id, err := a.clientAndID(args[0])
			if err != nil {
				return err
			}
			if until != "" {
				return a.waitUntil(cmd.Context(), c, id, until, timeout)
			}
			ctx := cmd.Context()
			if timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
				defer cancel()
			}
			first := 0
			for _, pid := range pids {
				code, err := a.waitProcess(ctx, cmd.Context(), c, id, pid, lines)
				if err != nil {
					return err
				}
				if first == 0 {
					first = code
				}
			}
			return exitCode(first)
		},
	}
	f := cmd.Flags()
	f.IntVar(&timeout, "timeout", 0, "give up waiting after this many seconds and exit 124; 0 = no limit")
	f.IntVar(&lines, "lines", 20, "how many of the last lines of output to print")
	f.StringVar(&until, "until", "", "wait until this shell command succeeds in the sandbox")
	return cmd
}

// waitProcess waits until ctx ends; parent tells a timeout from Ctrl-C.
func (a *App) waitProcess(ctx, parent context.Context, c *client.Client, id string, pid, lines int) (int, error) {
	const end = 1 << 50 // offsets past all output: only its end is of interest
	f := &follower{a: a, c: c, id: id, wake: true, pid: pid, out: end, err: end, emit: func(client.AttachFrame) error { return nil }}
	exit, err := f.follow(ctx)
	soon := false
	switch {
	case err == nil:
	case errors.Is(err, errMoves):
		exit, soon = nil, true
	case parent.Err() != nil:
		return 0, context.Canceled
	case ctx.Err() != nil:
		exit = nil
	case client.Unreachable(err) || client.IsStatus(err, 401):
		return 0, f.lost(err)
	default:
		return 0, err
	}
	look := parent
	if d, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		look, cancel = context.WithDeadline(parent, d.Add(lastLook))
		defer cancel()
	}
	if soon {
		var cancel context.CancelFunc
		look, cancel = context.WithTimeout(look, lastLook)
		defer cancel()
	}
	st, err := f.status(look, 64<<10)
	if err != nil {
		if exit == nil && look.Err() == context.DeadlineExceeded {
			if a.jsonOut {
				return 124, a.emit(map[string]any{"processId": pid, "status": "unknown", "timedOut": true})
			}
			fmt.Fprintf(a.Err, "crowdvm: no answer about process %d in time (exit 124); wait again with: crowdvm wait %s %d\n", pid, id, pid)
			return 124, nil
		}
		if exit == nil {
			return 0, err
		}
		st = &client.CommandStatus{ProcessID: pid, Status: exit.Status, ExitCode: exit.ExitCode, Signal: exit.Signal}
	}
	st.Stdout, st.Stderr = lastLines(st.Stdout, lines), lastLines(st.Stderr, lines)
	code := 124
	if !st.Running {
		code = commandExitCode(st.ExitCode, st.Signal)
	}
	if a.jsonOut {
		return code, a.emit(st)
	}
	fmt.Fprint(a.Out, st.Stdout)
	fmt.Fprint(a.Err, st.Stderr)
	took := ""
	from, ok1 := parseTime(st.StartedAt)
	to, ok2 := parseTime(st.FinishedAt)
	if ok1 && ok2 {
		took = " after " + shortDur(to.Sub(from))
	}
	if st.Running {
		fmt.Fprintf(a.Err, "crowdvm: process %d still runs (exit 124); wait again with: crowdvm wait %s %d\n", pid, id, pid)
	} else {
		fmt.Fprintf(a.Err, "crowdvm: process %d ended with exit code %d%s\n", pid, code, took)
	}
	return code, nil
}

// untilRound is how long one loop of wait --until runs in the sandbox, in
// seconds: it ends by itself soon after, also when the CLI was killed (a var
// so tests can shorten it).
var untilRound = 3600

// waitUntil runs the check in a loop in the sandbox, so that it costs one
// request and no round trips.
func (a *App) waitUntil(ctx context.Context, c *client.Client, id, check string, timeout int) error {
	parent, start := ctx, time.Now()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(timeout)*time.Second+lastLook)
		defer cancel()
	}
	q := shellQuote(check)
	var res *remoteResult
	var err error
	for left := timeout; ; left -= untilRound {
		round := untilRound
		if timeout > 0 {
			round = min(left, round)
		}
		res, err = a.runRemote(ctx, c, id, client.CommandRequest{TimeoutSeconds: round, Wake: true, StartWithin: c.Patience,
			// A check that bash cannot read never succeeds: its message is all this prints.
			Command: "bash -n -c " + q + " || exit 2; until bash -c " + q + " >/dev/null 2>&1 </dev/null; do sleep 1; done"},
			a.textFrames)
		if err != nil || !res.TimedOut || timeout > 0 && left <= round {
			break
		}
	}
	if err != nil && parent.Err() == nil && ctx.Err() != nil {
		res, err = &remoteResult{CommandResult: client.CommandResult{TimedOut: true}}, nil // no answer in time
	}
	if errors.Is(err, errMoves) {
		res, err = &remoteResult{CommandResult: client.CommandResult{TimedOut: true}}, nil
	}
	var ie infraError
	if errors.As(err, &ie) { // no point in attaching to the loop
		ie.next = "Wait again with the same command."
		return ie
	}
	if err != nil {
		return err
	}
	code := resultCode(res)
	return errors.Join(a.result(map[string]any{"event": "waited", "id": id, "until": check, "ok": code == 0, "timedOut": res.TimedOut}, func() {
		if res.TimedOut {
			fmt.Fprintf(a.Err, "crowdvm: not yet after %s (exit 124): %s\n", shortDur(time.Since(start)), check)
		}
	}), exitCode(code))
}

func lastLines(s string, n int) string {
	end := len(strings.TrimSuffix(s, "\n"))
	for i := end; ; n-- {
		if n <= 0 {
			return s[min(i+1, len(s)):]
		}
		if i = strings.LastIndexByte(s[:i], '\n'); i < 0 {
			return s
		}
	}
}
