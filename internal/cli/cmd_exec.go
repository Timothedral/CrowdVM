package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/crowdvm/crowdvm/internal/client"
	"github.com/spf13/cobra"
)

type execFlags struct {
	cwd                  string
	timeout              int
	stream, detach       bool
	status, kill, attach int
	push                 string
}

func (a *App) execCmd() *cobra.Command {
	var ef execFlags
	cmd := &cobra.Command{
		Use:   "exec [ID] [flags] [--] COMMAND...",
		Short: "Run a command in a sandbox and exit with its exit code",
		Long: `Run a command through the API (no SSH). One argument is a shell command
line; more arguments run as argv. The default timeout is 30 seconds; above 600
or with 0 (no limit) the command runs in the background and its output streams
live. Cut connections, a restarting server or a sleeping laptop do not stop the
command: exec reconnects for up to 10 minutes (CROWDVM_PATIENCE=SECONDS). Until
the command has started it tries for 100 seconds, or for a shorter --timeout.
Exit codes: the command's own; 124 = the timeout hit; 125 = an error of CrowdVM,
not of your command (the message on stderr says which, and how to go on; without
one, 125 is the command's own). ID may also be the
sandbox's name; without one the current sandbox runs the command.
Stdin is not passed to the command (the API has no stdin); to pipe data in,
use 'crowdvm ssh ID -- CMD'.`,
		Example: `  crowdvm exec bx_f7k2q9hd "npm test"
  crowdvm exec bx_f7k2q9hd --cwd my-repo --timeout 0 -- make -j16 test
  pid=$(crowdvm exec bx_f7k2q9hd --detach "npm run dev" | jq -r .processId)
  crowdvm exec bx_f7k2q9hd --status "$pid"
  crowdvm wait bx_f7k2q9hd "$pid"`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			defer func() { err = infra(err) }()
			first, rest, err := reparse(cmd, args, a.isSandboxName)
			if err != nil {
				return err
			}
			c, id, err := a.clientAndID(first)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			switch {
			case ef.status > 0:
				st, err := c.CommandStatus(ctx, id, ef.status, &client.CommandStatusOptions{TailBytes: 8192})
				if err != nil {
					return err
				}
				return a.result(st, func() { a.printStatus(st) })
			case ef.kill > 0:
				r, err := c.StopCommand(ctx, id, ef.kill)
				if err != nil {
					return err
				}
				return a.result(r, func() { a.printf("process %d stopped\n", ef.kill) })
			case ef.attach > 0:
				a.rawOutput(cmd)
				code, err := a.attach(ctx, c, id, ef.attach)
				if err != nil {
					return err
				}
				return exitCode(code)
			}
			if len(rest) == 0 {
				return usagef("no command given: crowdvm exec ID [--] COMMAND...")
			}
			a.warnStdin() // bugs-r16-opus 4
			if !ef.detach {
				a.rawOutput(cmd)
			}
			if ef.push != "" {
				to, err := a.push(ctx, c, id, ef.push, "")
				if err != nil {
					return err
				}
				if !cmd.Flags().Changed("cwd") {
					ef.cwd = to
				}
			}
			req := client.CommandRequest{Command: commandLine(rest), Cwd: ef.cwd, TimeoutSeconds: ef.timeout}
			if t := time.Duration(ef.timeout) * time.Second; t > 0 && t < time.Minute && cmd.Flags().Changed("timeout") {
				req.StartWithin = t // the default --timeout is shorter than some boots
			}
			code, err := a.runCommand(ctx, c, id, req, ef.detach, ef.stream)
			if err != nil {
				return err
			}
			return exitCode(code)
		},
	}
	cmd.Flags().SetInterspersed(false)
	f := cmd.Flags()
	f.StringVar(&ef.cwd, "cwd", "", "working directory, relative to /home/user")
	f.IntVar(&ef.timeout, "timeout", 30, "stop after this many seconds and exit 124; 0 = no limit")
	f.BoolVar(&ef.stream, "stream", false, "print output as it is written")
	f.BoolVar(&ef.detach, "detach", false, "run in the background and print the process id")
	f.IntVar(&ef.status, "status", 0, "show status and log tails of a detached process")
	f.IntVar(&ef.kill, "kill", 0, "stop a detached process and its children")
	f.IntVar(&ef.attach, "attach", 0, "print a detached process's output from its start until it ends (crowdvm wait prints only the end)")
	f.StringVar(&ef.push, "push", "", "push this local directory first and run in it")
	return cmd
}

// warnStdin tells the user that exec drops piped input: the API has no stdin
// (bugs-r16-opus 4). A terminal, /dev/null and an empty file stay silent.
func (a *App) warnStdin() {
	f, ok := a.In.(*os.File)
	if !ok {
		return
	}
	st, err := f.Stat()
	if err != nil {
		return
	}
	if m := st.Mode(); m&os.ModeNamedPipe != 0 || (m.IsRegular() && st.Size() > 0) {
		fmt.Fprintln(a.Err, "warning: crowdvm exec does not pass stdin to the command; use `crowdvm ssh ID -- CMD` to pipe data in")
	}
}

func exitCode(code int) error {
	if code == 0 {
		return nil
	}
	if code < 0 {
		code = 1
	}
	return exitError{code}
}

func (a *App) printStatus(st *client.CommandStatus) {
	a.printf("process %d: %s", st.ProcessID, st.Status)
	if st.ExitCode != nil {
		a.printf(" (exit %d)", *st.ExitCode)
	}
	if st.Command != "" {
		a.printf("  %s", st.Command)
	}
	a.printf("\n")
	if st.Running {
		a.info("to wait for its end: crowdvm wait ID %d\n", st.ProcessID)
	}
	if st.Stdout != "" {
		a.printf("--- stdout (tail) ---\n%s", st.Stdout)
		if st.Stdout[len(st.Stdout)-1] != '\n' {
			a.printf("\n")
		}
	}
	if st.Stderr != "" {
		a.printf("--- stderr (tail) ---\n%s", st.Stderr)
		if st.Stderr[len(st.Stderr)-1] != '\n' {
			a.printf("\n")
		}
	}
}

// runTTL is the auto-stop of a sandbox of `run`, pushed ahead while the
// command runs. It outlasts an outage as long as our patience, with time left
// to fetch the result.
const runTTL = 1800

func (a *App) runCmd() *cobra.Command {
	var sf sandboxFlags
	var from, pushDir, cwd string
	var timeout int
	var keep, personal bool
	cmd := &cobra.Command{
		Use:   "run [flags] [--] COMMAND...",
		Short: "Run one command in a new sandbox, then delete it",
		Long: `Create a sandbox, optionally push a directory, run the command with live
output, print time and credits, and delete the sandbox. Exits with the exit
code of the command; 124 = the timeout hit, 125 = an error of CrowdVM, not of
your command. Ctrl-C deletes the sandbox. When the connection is lost for good, the
command and its sandbox stay for up to 30 minutes and the message says how to
get the result. The sandbox takes no periodic snapshots (it is deleted anyway);
with --keep it snapshots as usual.

With --spare the job uses only CPU time that other sandboxes leave idle. When the
machine is needed, the sandbox ends and run exits with 125: start the job again.`,
		Example: `  crowdvm run -- npm test
  crowdvm run --from ci-base --type xlarge --push . -- make -j16 test`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			defer func() { err = infra(err) }()
			a.rawOutput(cmd)
			c, err := a.client()
			if err != nil {
				return err
			}
			env, err := parseEnv(sf.env)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			start := time.Now()
			labels, err := a.newLabels(sf.labels)
			if err != nil {
				return err
			}
			req := &client.CreateSandboxRequest{Type: sf.typ, Env: env, Labels: labels, Environment: sf.environment, NoEnv: sf.noEnv,
				FailFast: sf.failFast, From: from, TTLSeconds: client.TTLSeconds(runTTL), Name: "crowdvm run", Project: projectHash(), Spare: sf.spare}
			if req.Placement, err = a.placement(&sf); err != nil {
				return err
			}
			if !keep {
				req.Snapshots = boolPtr(false)
			}
			if personal {
				c.Org = ""
				req.Org = "personal"
			}
			res, err := c.CreateSandbox(ctx, req, "")
			if err != nil {
				return err
			}
			if err := spareIgnored(ctx, c, req, res); err != nil {
				return err
			}
			if res.Sandbox == nil {
				return fmt.Errorf("the server returned no sandbox")
			}
			id := res.Sandbox.ID
			a.info("%s: created\n", id)
			if keep && res.Sandbox.Snapshots != nil && !*res.Sandbox.Snapshots {
				a.info("  snapshots off: stopping it (also the TTL auto-stop) erases it\n")
			}
			cleanup := func() bool {
				if keep {
					kctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					_, _ = c.UpdateSandbox(kctx, id, &client.UpdateSandboxRequest{TTLSeconds: client.TTLSeconds(900)})
					return false
				}
				dctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				_, err := c.DeleteSandbox(dctx, id)
				return err == nil
			}
			a.noDelHint = !keep // bugs-r16-opus 6
			code, runErr := func() (int, error) {
				sb, err := a.waitReady(ctx, c, id, res.Sandbox.State)
				if err != nil {
					return 0, err
				}
				*res.Sandbox = *sb
				// Keep the sandbox alive while files are copied and the command runs.
				kctx, stop := context.WithCancel(ctx)
				defer stop()
				go a.keepAlive(kctx, c, id)
				if pushDir != "" {
					to, err := a.push(ctx, c, id, pushDir, "")
					if err != nil {
						return 0, err
					}
					if cwd == "" {
						cwd = to
					}
				}
				return a.runCommand(ctx, c, id, client.CommandRequest{Command: commandLine(args), Cwd: cwd, TimeoutSeconds: timeout, StartWithin: c.Patience}, false, true)
			}()
			if sf.spare && (runErr != nil || code != 0) && spareEnded(c, id) {
				runErr = errSpareEnded
			} else if (runErr != nil || code != 0) && a.moves() && takenBack(c, id) {
				runErr = errTakenBack
			}
			// The command runs on without us: its sandbox stays.
			var ie infraError
			if errors.As(runErr, &ie) && ie.next != "" {
				ie.next += "; then: crowdvm delete " + id + " --yes (it stops by itself within 30 minutes)"
				return ie
			}
			// read the cost before the delete: a deleted sandbox has no usage any more
			uctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			usage, usageErr := c.SandboxUsage(uctx, id, "", "")
			cancel()
			deleted := cleanup()
			elapsed := time.Since(start)
			var exitVal any = code // bugs-r16-sonnet 7: no exit code when the run itself failed
			if runErr != nil {
				exitVal = nil
			}
			summary := map[string]any{"event": "summary", "id": id, "exitCode": exitVal, "elapsedSeconds": int(elapsed.Seconds()),
				"sandboxType": firstNonEmpty(res.Sandbox.Type, sf.typ, "default"), "deleted": deleted}
			if usageErr == nil && id != "" {
				summary["credits"] = firstFloat(usage.Credits, usage.Dollars)
				summary["dollars"] = usage.Dollars
				if hint := endHint(usage.Memory); hint != "" {
					summary["hint"] = hint
				}
			}
			if a.jsonOut {
				a.emit(summary)
			} else {
				tail := "kept (stops in 15 minutes)"
				if deleted {
					tail = "deleted"
				} else if !keep {
					tail = "NOT deleted; run: crowdvm delete " + id + " --yes"
				}
				cr := ""
				if v, ok := summary["credits"].(float64); ok {
					cr = fmt.Sprintf(" · %.4f credits", v)
				}
				exitText := fmt.Sprintf("exit %d", code)
				if runErr != nil {
					exitText = "failed"
				}
				fmt.Fprintf(a.Err, "%s · %s · %s%s · %s %s\n", exitText, shortDur(elapsed), summary["sandboxType"], cr, id, tail)
				if hint, ok := summary["hint"]; ok {
					fmt.Fprintln(a.Err, hint)
				}
			}
			if runErr != nil {
				return runErr
			}
			return exitCode(code)
		},
	}
	cmd.Flags().SetInterspersed(false)
	sf.bind(cmd, false)
	sf.bindLabels(cmd)
	sf.bindSpare(cmd)
	f := cmd.Flags()
	f.StringVar(&from, "from", "", "start from a saved snapshot or share code")
	f.StringVar(&pushDir, "push", "", "copy this local directory in first and run there")
	f.StringVar(&cwd, "cwd", "", "working directory, relative to /home/user")
	f.IntVar(&timeout, "timeout", 0, "stop after this many seconds and exit 124 (0 = no limit)")
	f.BoolVar(&keep, "keep", false, "keep the sandbox afterwards (it stops 15 minutes later)")
	f.BoolVar(&personal, "personal", false, "bill your personal account")
	return cmd
}

func firstFloat(p *float64, d float64) float64 {
	if p != nil {
		return *p
	}
	return d
}

// keepAlive pushes the auto-stop ahead every 5 minutes.
func (a *App) keepAlive(ctx context.Context, c *client.Client, id string) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_, _ = c.UpdateSandbox(ctx, id, &client.UpdateSandboxRequest{TTLSeconds: client.TTLSeconds(runTTL)})
		}
	}
}

func (a *App) pushCmd() *cobra.Command {
	var to string
	cmd := &cobra.Command{
		Use:   "push ID DIR",
		Short: "Copy a local directory into a sandbox (git-aware)",
		Long: `Copy a local directory into the sandbox. In a git repository only tracked files
and new files that .gitignore does not exclude are sent (node_modules, build
output and .git stay local). Default target: /home/user/<dir name>.

Below /home/user only what differs from the last push is uploaded. Files that
differ in the sandbox are replaced. A file you deleted here is deleted there
too, but only if this directory was the last to push there, pushed that file,
and nobody changed it since. While a command runs in that folder nothing is
deleted; a later push does it. All other files in the sandbox stay.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, id, err := a.clientAndID(args[0])
			if err != nil {
				return err
			}
			dest, err := a.push(cmd.Context(), c, id, args[1], to)
			if err != nil {
				return err
			}
			if !a.jsonOut {
				a.printf("pushed %s → %s:%s\n", args[1], id, dest)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&to, "to", "", "directory on the sandbox (default /home/user/<dir name>)")
	return cmd
}

// push uploads dir and returns the remote directory.
func (a *App) push(ctx context.Context, c *client.Client, id, dir, to string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if !isDir(abs) {
		return "", usagef("%s is not a directory", dir)
	}
	if to == "" {
		to = "/home/user/" + filepath.Base(abs)
	}
	to = path.Clean(remotePath(to))
	var p *pushed
	if strings.HasPrefix(to, "/home/user/") { // sync.py works as the sandbox user
		if p, err = a.pushChanges(ctx, c, id, abs, to); err != nil {
			return "", err
		}
	}
	if p == nil {
		files, err := a.pushFiles(abs)
		if err != nil {
			return "", err
		}
		p = &pushed{}
		if p.files, p.bytes, err = a.uploadTree(ctx, c, id, abs, files, to, false); err != nil {
			return "", err
		}
	}
	if a.jsonOut {
		a.emit(map[string]any{"event": "pushed", "id": id, "to": to, "files": p.files, "bytes": p.bytes, "unchanged": p.unchanged, "deleted": p.deleted})
	} else {
		unchanged := ""
		if p.unchanged > 0 {
			unchanged = fmt.Sprintf(", %d unchanged", p.unchanged)
		}
		if p.deleted > 0 {
			unchanged += fmt.Sprintf(", deleted %d that are gone here", p.deleted)
		}
		a.info("pushed %d files (%s) to %s%s\n", p.files, humanBytes(p.bytes), to, unchanged)
	}
	return to, nil
}

func (a *App) historyCmd() *cobra.Command {
	var limit int
	var mode string
	var stderr, follow bool
	cmd := &cobra.Command{
		Use:   "history ID [COMMAND_ID]",
		Short: "List commands that ran in a sandbox, or print one's stored output",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, id, err := a.clientAndID(args[0])
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if len(args) == 1 {
				h, err := c.CommandHistory(ctx, id, mode, "", limit, "")
				if err != nil {
					return err
				}
				if a.jsonOut {
					a.emit(h)
					return nil
				}
				var rows [][]string
				for _, r := range h.Commands {
					ec := "-"
					if r.ExitCode != nil {
						ec = strconv.Itoa(*r.ExitCode)
					}
					rows = append(rows, []string{r.CommandID, r.Mode, r.Status, ec, ago(r.StartedAt), truncate(r.Command, 60)})
				}
				table(a.Out, "HISTORY\tMODE\tSTATUS\tEXIT\tSTARTED\tCOMMAND", rows)
				return nil
			}
			a.rawOutput(cmd)
			stream := "stdout"
			w := a.Out
			if stderr {
				stream, w = "stderr", a.Err
			}
			var off int64
			for {
				l, err := c.CommandLogs(ctx, id, args[1], stream, off, 0)
				if err != nil {
					return err
				}
				if a.jsonOut {
					a.emit(l)
				} else {
					w.Write(l.Bytes())
				}
				if l.NextOffset > off {
					off = l.NextOffset
					if !l.Done {
						continue
					}
				}
				if !follow || l.Done {
					return nil
				}
				if err := sleepCtx(ctx, a.Poll); err != nil {
					return err
				}
			}
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 20, "how many commands to list (max 100)")
	cmd.Flags().StringVar(&mode, "mode", "", "only these modes: commands, process, sync, stream, detached")
	cmd.Flags().BoolVar(&stderr, "stderr", false, "print stderr instead of stdout")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing new output until the command ends")
	return cmd
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func (a *App) psCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ps ID",
		Short: "List the processes in a sandbox, busiest first",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, id, err := a.clientAndID(args[0])
			if err != nil {
				return err
			}
			pl, err := c.Processes(cmd.Context(), id)
			if err != nil {
				return err
			}
			if a.jsonOut {
				a.emit(pl)
				return nil
			}
			if !pl.Live && pl.SampledAt != "" {
				a.printf("last sample: %s (%s)\n", pl.SampledAt, ago(pl.SampledAt))
			}
			var rows [][]string
			for _, p := range pl.Processes {
				rows = append(rows, []string{strconv.Itoa(p.PID), fmt.Sprintf("%.1f", p.CPUPercent),
					fmt.Sprintf("%.0f", p.MemoryMB), p.User, firstNonEmpty(p.CommandID, "-"), truncate(p.Command, 70)})
			}
			table(a.Out, "PID\tCPU%\tMEM MB\tUSER\tHISTORY\tCOMMAND", rows)
			return nil
		},
	}
}

func commandExitCode(code *int, signal string) int {
	if code != nil {
		return *code
	}
	names := []string{"", "SIGHUP", "SIGINT", "SIGQUIT", "SIGILL", "SIGTRAP", "SIGABRT", "SIGBUS", "SIGFPE", "SIGKILL", "SIGUSR1", "SIGSEGV", "SIGUSR2", "SIGPIPE", "SIGALRM", "SIGTERM", "SIGSTKFLT", "SIGCHLD", "SIGCONT", "SIGSTOP", "SIGTSTP", "SIGTTIN", "SIGTTOU", "SIGURG", "SIGXCPU", "SIGXFSZ", "SIGVTALRM", "SIGPROF", "SIGWINCH", "SIGIO", "SIGPWR", "SIGSYS"}
	for n, name := range names {
		if n > 0 && name == signal {
			return 128 + n
		}
	}
	return 1
}
