package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/crowdvm/crowdvm/internal/client"
	"github.com/spf13/cobra"
)

const (
	maxTaskGB    = 7
	taskRestarts = 3                // after that somebody else needs the machines
	taskWait     = 15 * time.Minute // for a place, as `run` waits for a machine
	taskKeep     = 30 * time.Second // how often it keeps its place
)

// taskAsk is how often a task asks again for a place (a var for the test).
var taskAsk = 2 * time.Second

var errTaskLost = errors.New("the task lost its place")

type task struct {
	command, push, cwd string
	timeout, memory    int
	failFast           bool
}

func (a *App) taskCmd() *cobra.Command {
	var t task
	cmd := &cobra.Command{
		Use:   "task [flags] [--] COMMAND...",
		Short: "Run a small command in the gaps between sandboxes",
		Long: `Run a small command on RAM and CPU time that sandboxes leave over. There is no
size to choose and nothing to delete: your tasks share a sandbox of their own on
a machine with room, many at a time, which starts with the first task and ends a
few minutes after the last. The exit code is the command's; 124 = the timeout
hit, 125 = an error of CrowdVM, not of your command.

A task may run more than once: when its machine is needed for a sandbox, or when
it runs out of RAM, it starts again elsewhere or with more. So use it for work
that can be repeated: builds, tests, linters. To not mix up the runs, its stdout
appears at the end, unless it goes to a terminal; its stderr appears at once.

Your tasks see each other's processes, files and ports. With --push, a later
task from the same directory finds what an earlier one built there. For servers
on fixed ports, code you do not trust, GPUs or results to copy back use
'crowdvm run' or 'crowdvm new'.`,
		Example: `  crowdvm task --push . -- go test ./...
  crowdvm task --push . --memory 4 --cwd web -- "npm ci && npm test"`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			defer func() { err = infra(err) }()
			if t.memory < 1 || t.memory > maxTaskGB {
				return usagef("--memory must be 1 to %d (GB); for more use crowdvm run --type", maxTaskGB)
			}
			a.rawOutput(cmd)
			c, err := a.client()
			if err != nil {
				return err
			}
			t.command = commandLine(args)
			code, err := a.runTask(cmd.Context(), c, t)
			if err != nil {
				return err
			}
			return exitCode(code)
		},
	}
	cmd.Flags().SetInterspersed(false)
	f := cmd.Flags()
	f.StringVar(&t.push, "push", "", "copy this local directory in first and run there")
	f.StringVar(&t.cwd, "cwd", "", "working directory, relative to the pushed one")
	f.IntVar(&t.memory, "memory", 1, "GB of RAM to start with; a task that needs more starts again with twice as much, up to 7")
	f.IntVar(&t.timeout, "timeout", 0, "stop after this many seconds and exit 124 (0 = no limit)")
	f.BoolVar(&t.failFast, "fail-fast", false, "fail with no_ready_machine instead of waiting for room")
	return cmd
}

// runTask runs t until it ends by itself.
func (a *App) runTask(ctx context.Context, c *client.Client, t task) (int, error) {
	out, start := a.Out, time.Now()
	defer func(d bool) { a.Out, a.noDelHint = out, d }(a.noDelHint)
	a.noDelHint = true
	for lost := 0; ; {
		var kept *os.File
		if !isTerminal(out) {
			f, err := os.CreateTemp("", "crowdvm-task-")
			if err != nil {
				return 0, err
			}
			_ = os.Remove(f.Name()) // Windows refuses while it is open
			a.Out, kept = f, f
		}
		discard := func() {
			if kept != nil {
				kept.Close()
				_ = os.Remove(kept.Name())
			}
		}
		place, res, code, err := a.tryTask(ctx, c, t)
		switch {
		case errors.Is(err, errTaskLost) && lost < taskRestarts:
			lost++
			a.info("crowdvm: the task's machine was needed or went away; starting it again\n")
			discard()
			continue
		case errors.Is(err, errTaskLost):
			err = fmt.Errorf("the task lost its place %d times, the machines are needed for sandboxes; try later, or use crowdvm run", lost+1)
		case err == nil && res.OOMKilled && code != 0 && t.memory < maxTaskGB:
			t.memory = min(2*t.memory, maxTaskGB)
			a.info("crowdvm: the task ran out of RAM; starting it again with %d GB\n", t.memory)
			discard()
			continue
		case err == nil && res.OOMKilled && code != 0:
			a.info("crowdvm: the task ran out of RAM (%d GB); for more use crowdvm run --type\n", t.memory)
		}
		if ie := (infraError{}); errors.As(err, &ie) && ie.next != "" {
			ie.next = "The server ends the task if it still runs; start it again." // nobody keeps its place
			err = ie
		}
		if kept != nil {
			_, werr := kept.Seek(0, io.SeekStart)
			if werr == nil {
				_, werr = io.Copy(out, kept)
			}
			discard()
			if err == nil {
				err = werr
			}
		}
		a.Out = out
		if err == nil && a.jsonOut {
			a.emit(map[string]any{"event": "summary", "exitCode": code, "elapsedSeconds": int(time.Since(start).Seconds()), "sandboxId": place.SandboxID, "memoryGB": place.MemoryGB, "restarts": lost})
		}
		return code, err
	}
}

// tryTask runs t once. errTaskLost: the server took its place away.
func (a *App) tryTask(ctx context.Context, c *client.Client, t task) (place *client.Task, res *remoteResult, code int, err error) {
	req, dir := client.TaskRequest{MemoryGB: t.memory}, ""
	if t.push != "" {
		if dir, err = filepath.Abs(t.push); err != nil {
			return nil, nil, 0, err
		}
		if !isDir(dir) {
			return nil, nil, 0, usagef("%s is not a directory", t.push)
		}
		host, _ := os.Hostname()
		req.Key = hash(host, "\x00", dir)[:16] // short: it is part of a path
	}
	b := make([]byte, 16)
	rand.Read(b)
	id := hex.EncodeToString(b)
	defer func() { // also when its answer was lost
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = c.DeleteTask(dctx, id)
	}()
	if place, err = a.taskPlace(ctx, c, id, req, t.failFast); err != nil {
		return nil, nil, 0, err
	}
	keep := req
	keep.SandboxID, keep.Directory = place.SandboxID, place.Directory
	lost := func(ctx context.Context) bool {
		_, err := c.PutTask(ctx, id, keep)
		return client.IsCode(err, "task_lost")
	}
	tctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		for tick := time.NewTicker(taskKeep); ; {
			select {
			case <-tctx.Done():
				tick.Stop()
				return
			case <-tick.C:
				if lost(tctx) {
					stop()
				}
			}
		}
	}()
	res, code, err = func() (*remoteResult, int, error) {
		if _, err := a.waitReady(tctx, c, place.SandboxID, ""); err != nil {
			return nil, 0, err
		}
		cmd := client.CommandRequest{Command: t.command, TimeoutSeconds: t.timeout, StartWithin: c.Patience, StartKey: id, MemoryMiB: place.MemoryGB << 10}
		cwd := place.Directory
		if dir != "" {
			to, err := a.push(tctx, c, place.SandboxID, dir, place.Directory+"/"+filepath.Base(dir))
			if err != nil {
				return nil, 0, err
			}
			cwd = to
		}
		cwd = path.Join(cwd, t.cwd)
		if dir == "" {
			cmd.Command = "mkdir -p " + shellQuote(cwd) + " && cd " + shellQuote(cwd) + " || exit\n" + cmd.Command
		} else {
			cmd.Cwd = cwd
		}
		return a.runFollowed(tctx, c, place.SandboxID, cmd, true)
	}()
	if ctx.Err() != nil {
		return place, res, code, ctx.Err()
	}
	if err != nil || code != 0 {
		lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if lost(lctx) {
			return place, res, code, errTaskLost
		}
	}
	return place, res, code, err
}

// taskPlace waits for a place for the task.
func (a *App) taskPlace(ctx context.Context, c *client.Client, id string, req client.TaskRequest, failFast bool) (*client.Task, error) {
	for start, told := time.Now(), false; ; {
		p, err := c.PutTask(ctx, id, req)
		if e, ok := client.AsError(err); ok && e.Status == 404 {
			return nil, &client.Error{Code: "not_supported", Message: "this server is too old for tasks; update it or use crowdvm run --spare"}
		}
		if !client.IsCode(err, "no_ready_machine") || failFast || time.Since(start) > taskWait {
			return p, err
		}
		if !told {
			told = true
			a.info("waiting for room...\n")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(taskAsk):
		}
	}
}
