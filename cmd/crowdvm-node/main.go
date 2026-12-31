// Command crowdvm-node is the CrowdVM node app: it benchmarks the machine,
// joins a CrowdVM server and hosts sandbox VMs for the pool within the
// capacity the owner shares.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/crowdvm/crowdvm/internal/compat"
	"github.com/crowdvm/crowdvm/internal/node"
	"github.com/crowdvm/crowdvm/internal/node/bench"
	"github.com/crowdvm/crowdvm/internal/node/service"
	"github.com/crowdvm/crowdvm/internal/proto"
)

func main() {
	if err := rootCmd().Execute(); err != nil {
		var code exitCode
		if errors.As(err, &code) {
			os.Exit(int(code))
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type globals struct {
	dataDir string
	verbose bool
}

func rootCmd() *cobra.Command {
	g := &globals{}
	root := &cobra.Command{
		Use:           "crowdvm-node",
		Short:         "Lend this machine's compute to a CrowdVM pool",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&g.dataDir, "data-dir", node.DefaultDataDir(), "node data directory (config, images, snapshots, VMs)")
	root.PersistentFlags().BoolVarP(&g.verbose, "verbose", "v", false, "debug logging")
	root.AddCommand(joinCmd(g), runCmd(g), benchCmd(g), statusCmd(g), openCmd(g), configCmd(g), imageCmd(g),
		installServiceCmd(g), uninstallServiceCmd(), updateCmd(g), versionCmd())
	addTray(root, g)
	addGPU(root)
	return root
}

func (g *globals) logger() *slog.Logger { return g.loggerTo(os.Stderr) }

func (g *globals) loggerTo(w io.Writer) *slog.Logger {
	lvl := slog.LevelInfo
	if g.verbose {
		lvl = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: lvl}))
}

// daemonLogger logs to w through a logWriter, so a blocked w does not block
// the daemon; flush writes out what is queued before it exits.
func (g *globals) daemonLogger(w io.Writer) (log *slog.Logger, flush func()) {
	lw := newLogWriter(w, 1000)
	log = g.loggerTo(lw)
	slog.SetDefault(log) // and the standard log, which http.Server writes its errors to
	return log, func() { lw.Flush(5 * time.Second) }
}

func (g *globals) config() (*node.Config, error) {
	return node.LoadConfig(g.dataDir)
}

func signalCtx() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// nodeFlags are the settings shared by join and run; set flags are saved to
// the config file.
type nodeFlags struct {
	cpus, maxSandboxes          int
	memory, disk                string
	reserve                     string
	driver, directHost, guest   string
	cli                         string
	name, uiAddr, snapshotEvery string
	net                         string
}

func (f *nodeFlags) register(c *cobra.Command) {
	fl := c.Flags()
	fl.IntVar(&f.cpus, "cpus", 0, "vCPUs to share (default: half the logical CPUs)")
	fl.StringVar(&f.memory, "memory", "", "memory to share, e.g. 16G (default: half the RAM)")
	fl.StringVar(&f.disk, "disk", "", "most disk space CrowdVM may use on this drive, everything included, e.g. 200G (default: join asks; auto = half of what is free)")
	fl.String("disk-overcommit", "", "")
	_ = fl.MarkDeprecated("disk-overcommit", "it does nothing any more: --disk is the real space CrowdVM may use")
	fl.StringVar(&f.reserve, "disk-reserve", "", "free space always kept on this machine's disk, e.g. 20G (default 10G)")
	fl.IntVar(&f.maxSandboxes, "max-sandboxes", 0, "max concurrent sandboxes (default: cpus/2)")
	fl.StringVar(&f.driver, "driver", "", "VM driver: qemu | process (process = no isolation, dev/tests only)")
	fl.StringVar(&f.directHost, "direct-host", "", "LAN or Tailscale IP on which to publish per-sandbox ssh ports")
	fl.StringVar(&f.guest, "guest-binary", "", "crowdvm-guest binary for the config drive (default: next to crowdvm-node)")
	fl.StringVar(&f.cli, "cli-binary", "", `linux/amd64 crowdvm CLI for the config drive, installed in sandboxes as crowdvm/host/boat (default: crowdvm-linux-amd64, or crowdvm on linux/amd64, next to crowdvm-node; "off" to disable)`)
	fl.StringVar(&f.name, "name", "", "node name (default: hostname)")
	fl.StringVar(&f.uiAddr, "ui-addr", "", `local status UI address (default 127.0.0.1:8421, "off" to disable)`)
	fl.StringVar(&f.snapshotEvery, "snapshot-interval", "", `periodic live snapshot interval override, e.g. 5m or "off" (default: server setting, once a day)`)
	fl.StringVar(&f.net, "net", "", "guest networking: netstack (default; blocks this machine, LAN and tailnet) | slirp (INSECURE fallback)")
}

func (f *nodeFlags) apply(c *cobra.Command, cfg *node.Config) error {
	set := func(flag, key, val string) error {
		if c.Flags().Changed(flag) {
			return cfg.Set(key, val)
		}
		return nil
	}
	for _, e := range []struct{ flag, key, val string }{
		{"cpus", "cpus", fmt.Sprint(f.cpus)}, {"memory", "memory", f.memory}, {"disk", "disk", f.disk},
		{"max-sandboxes", "max-sandboxes", fmt.Sprint(f.maxSandboxes)}, {"driver", "driver", f.driver},
		{"direct-host", "direct-host", f.directHost}, {"guest-binary", "guest-binary", f.guest}, {"cli-binary", "cli-binary", f.cli},
		{"disk-reserve", "disk-reserve", f.reserve},
		{"name", "name", f.name}, {"ui-addr", "ui-addr", f.uiAddr}, {"snapshot-interval", "snapshot-interval", f.snapshotEvery},
		{"net", "net", f.net},
	} {
		if err := set(e.flag, e.key, e.val); err != nil {
			return err
		}
	}
	if cfg.Driver == "" {
		cfg.Driver = "qemu"
	}
	return nil
}

// ---------------------------------------------------------------------------

// askDisk asks how much disk CrowdVM may use. Enter (or no answer) keeps the
// automatic limit, which follows the drive.
func askDisk(in io.Reader, out io.Writer, cfg *node.Config) {
	ds := node.MeasureDisk(*cfg)
	r := bufio.NewReader(in)
	for {
		fmt.Fprintf(out, "How much disk space may CrowdVM use? This drive has %d GiB free. [Enter = half of it, %d GiB]: ", ds.FreeBytes>>30, ds.LimitBytes>>30)
		line, err := r.ReadString('\n')
		e := cfg.Set("disk", strings.TrimSpace(line))
		if e == nil || err != nil {
			return
		}
		fmt.Fprintf(out, "%v; answer like 200G\n", e)
	}
}

func joinCmd(g *globals) *cobra.Command {
	var f nodeFlags
	var server, token string
	var skipBench bool
	c := &cobra.Command{
		Use:   "join --server URL --token TOKEN",
		Short: "Benchmark this machine and register it with a CrowdVM server",
		RunE: func(c *cobra.Command, _ []string) error {
			if server == "" || token == "" {
				return errors.New("--server and --token are required")
			}
			cfg, err := g.config()
			if err != nil {
				return err
			}
			if err := f.apply(c, cfg); err != nil {
				return err
			}
			if cfg.DiskGiB == 0 && !c.Flags().Changed("disk") && os.Getenv("CI") == "" && term.IsTerminal(int(os.Stdin.Fd())) {
				askDisk(os.Stdin, os.Stderr, cfg)
			}
			drv, err := newDriver(cfg, g.logger())
			if err != nil {
				return err
			}
			defer drv.Close()
			n := node.New(cfg, drv, g.logger())
			if !skipBench {
				fmt.Fprintln(os.Stderr, "benchmarking this machine (network is measured once connected)…")
				if _, err := n.RunBenchmark(c.Context(), false); err != nil {
					return err
				}
			}
			if err := node.Join(c.Context(), cfg, server, token, n.Info()); err != nil {
				return err
			}
			b, _ := node.LoadBenchmark(cfg.DataDir)
			fmt.Printf("joined %s as %s (%s)\n", cfg.Server, cfg.NodeID, cfg.NodeName())
			if b.Tier != "" {
				fmt.Printf("benchmark: score %d, tier %s\n", b.Score, b.Tier)
			}
			cp := cfg.Capacity()
			plural := "es"
			if cp.MaxSandboxes == 1 {
				plural = ""
			}
			fmt.Printf("sharing: %d vCPU, %d MiB memory, up to %d sandbox%s\n", cp.VCPU, cp.MemoryMiB, cp.MaxSandboxes, plural)
			fmt.Printf("disk:    %s (change it: crowdvm-node config set disk 200G)\n", node.MeasureDisk(*cfg))
			// A non-default data dir must be passed again, or run/install-service
			// would look for a config that is not there (field test).
			cmdName := "crowdvm-node"
			if g.dataDir != node.DefaultDataDir() {
				cmdName += " --data-dir " + shellArg(g.dataDir)
			}
			fmt.Printf("start it with: %s run   (or %s install-service)\n", cmdName, cmdName)
			return nil
		},
	}
	c.Flags().StringVar(&server, "server", "", "server URL, e.g. http://192.168.1.10:8420")
	c.Flags().StringVar(&token, "token", "", "join token from the server admin")
	c.Flags().BoolVar(&skipBench, "skip-bench", false, "register without benchmarking (runs on first start)")
	f.register(c)
	return c
}

// supervisedByService: a service manager restarts this daemon when it exits
// with an error (a variable for tests).
var supervisedByService = service.RestartsOnExit

func runCmd(g *globals) *cobra.Command {
	var f nodeFlags
	c := &cobra.Command{
		Use:   "run",
		Short: "Run the node daemon (connects to the server and hosts VMs)",
		RunE: func(c *cobra.Command, _ []string) error {
			// Count this start of an updated build (or roll it back) before
			// anything it could fail at: a build that cannot even read its
			// config must not crash-loop for good (bugs-r18-opus 5). Only the
			// data dir is needed.
			counted := false
			if supervisedByService() {
				counted = true
				if back, err := node.CheckUpdateStart(c.Context(), &node.Config{DataDir: g.dataDir}, ""); err != nil {
					fmt.Fprintln(os.Stderr, "pending update:", err)
				} else if back {
					fmt.Fprintln(os.Stderr, "rolled back the updated crowdvm-node: it did not reach the server; restarting into the previous build")
					return service.ErrRestart
				}
			}
			cfg, err := g.config()
			if err != nil {
				return err
			}
			if err := f.apply(c, cfg); err != nil {
				return err
			}
			// Before the flags are saved and a driver is built: a second
			// daemon must change nothing (bugs-r13-sonnet 1).
			release, err := node.LockDataDir(cfg.DataDir)
			if err != nil {
				return err
			}
			defer release()
			if c.Flags().NFlag() > 0 {
				if err := cfg.Save(); err != nil {
					return err
				}
			}
			// supervised: a service manager starts the daemon again after it
			// exits with an error, so the local page may offer "Restart node".
			daemon := func(ctx context.Context, log *slog.Logger, supervised bool) (err error) {
				// Secure layer: no core dumps of this process or the VMs it
				// starts (a QEMU core holds the guest's RAM) and no reading
				// this process's memory from the owner's other processes.
				if err := node.NoDumps(); err != nil {
					log.Warn("cannot disable core dumps", "err", err)
				}
				if supervised {
					// The unit comes from this build, not from the one that
					// downloaded it; a changed unit applies on a restart (the
					// next start finds nothing to change).
					var out strings.Builder
					if changed, err := service.Refresh(&out); err != nil {
						log.Warn("cannot update the service unit", "err", err)
					} else if changed {
						log.Info("service unit updated; restarting to apply it", "out", strings.TrimSpace(out.String()))
						return service.ErrRestart
					}
					// Count this start of a new build, or roll back one that
					// never reached the server (unless done above).
					if !counted {
						if back, err := node.CheckUpdateStart(ctx, cfg, ""); err != nil {
							log.Warn("pending update", "err", err)
						} else if back {
							log.Warn("rolled back the updated crowdvm-node: it did not reach the server; restarting into the previous build")
							return service.ErrRestart
						}
					}
				}
				drv, err := newDriver(cfg, log)
				if err != nil {
					return err
				}
				defer drv.Close()
				n := node.New(cfg, drv, log)
				ctx, stop := context.WithCancel(ctx)
				defer stop()
				var restart atomic.Bool
				if supervised {
					n.SetRestarter(func() {
						log.Info("restarting (asked on the local page, or after an update)")
						restart.Store(true)
						stop()
					})
				}
				defer func() {
					if restart.Load() && err == nil {
						err = service.ErrRestart // non-zero exit: the service manager starts it again
					}
				}()
				if addr := cfg.UIListen(); addr != "off" {
					go func() {
						if err := n.ServeUI(ctx, addr); err != nil {
							log.Warn("status UI disabled", "addr", addr, "err", err)
						}
					}()
				}
				log.Info("crowdvm-node starting", "version", node.Version, "node", cfg.NodeID, "server", cfg.Server, "driver", drv.Name(), "data", cfg.DataDir)
				err = n.Run(ctx)
				return err
			}
			// Started by the Windows service manager: no console, log to a file.
			if handled, err := service.RunService(func(ctx context.Context) error {
				f, err := os.OpenFile(filepath.Join(cfg.DataDir, "node.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
				if err != nil {
					return err
				}
				defer f.Close()
				log, flush := g.daemonLogger(f)
				defer flush()
				return daemon(ctx, log, true)
			}); handled {
				return err
			}
			ctx, cancel := signalCtx()
			defer cancel()
			log, flush := g.daemonLogger(os.Stderr)
			defer flush()
			return daemon(ctx, log, service.RestartsOnExit())
		},
	}
	f.register(c)
	return c
}

// daemonError is a refusal from the running daemon's local API.
type daemonError struct {
	status int
	msg    string
}

func (e *daemonError) Error() string { return e.msg }

func daemonStatus(err error) int {
	var de *daemonError
	if errors.As(err, &de) {
		return de.status
	}
	return 0
}

// uiURL is the local daemon's status UI base URL.
func uiURL(cfg *node.Config) string {
	addr := cfg.UIListen()
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	addr = strings.Replace(addr, "0.0.0.0:", "127.0.0.1:", 1)
	return "http://" + addr
}

// daemon calls the running daemon's local API; ok=false when it isn't running.
func daemon(ctx context.Context, cfg *node.Config, method, path string, out any) (bool, error) {
	return daemonBody(ctx, cfg, method, path, "", out)
}

func daemonBody(ctx context.Context, cfg *node.Config, method, path, body string, out any) (bool, error) {
	if cfg.UIListen() == "off" {
		return false, nil
	}
	// bugs-r12-opus 2: no verified daemon (nobody answers, or the listener
	// can't prove it holds the token): treat it as not running, send nothing.
	token := verifiedToken(ctx, cfg)
	if token == "" {
		return false, nil
	}
	req, _ := http.NewRequestWithContext(ctx, method, uiURL(cfg)+path, strings.NewReader(body))
	req.Header.Set(node.UIHeader, "cli")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
			return true, &daemonError{status: resp.StatusCode, msg: e.Error.Message}
		}
		return true, &daemonError{status: resp.StatusCode, msg: fmt.Sprintf("daemon: %s: %s", resp.Status, bytes.TrimSpace(b))}
	}
	if out != nil {
		return true, json.Unmarshal(b, out)
	}
	return true, nil
}

func benchCmd(g *globals) *cobra.Command {
	var asJSON, quick, local bool
	c := &cobra.Command{
		Use:   "bench",
		Short: "Benchmark this machine (CPU, memory, disk, network to the server, GPUs, virtualization)",
		RunE: func(c *cobra.Command, _ []string) error {
			cfg, err := g.config()
			if err != nil {
				return err
			}
			ctx, cancel := signalCtx()
			defer cancel()
			var b proto.Benchmark
			q := "?wait=1"
			if quick {
				q += "&quick=1"
			}
			ran := false
			if !local {
				if ran, err = daemon(ctx, cfg, "POST", "/api/bench"+q, &b); err != nil {
					return err
				}
			}
			if !ran {
				b, err = localBench(ctx, g, cfg, quick, !asJSON)
				if err != nil {
					return err
				}
			}
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(b)
			}
			printBench(os.Stdout, b)
			return nil
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	c.Flags().BoolVar(&quick, "quick", false, "quick run (< 5 s, less accurate)")
	c.Flags().BoolVar(&local, "local", false, "don't ask the running daemon; benchmark in this process")
	return c
}

// localBench runs the benchmark in-process; with a joined node the network
// test runs over a short-lived server session.
func localBench(ctx context.Context, g *globals, cfg *node.Config, quick, progress bool) (proto.Benchmark, error) {
	if cfg.Server == "" || cfg.NodeToken == "" {
		o := bench.Options{Quick: quick, Dir: cfg.DataDir}
		if progress {
			o.Log = func(f string, a ...any) { fmt.Fprintf(os.Stderr, "  "+f+"\n", a...) }
		}
		b := bench.Run(ctx, o)
		return b, node.SaveBenchmark(cfg.DataDir, b)
	}
	drv, err := newDriver(cfg, g.logger())
	if err != nil {
		return proto.Benchmark{}, err
	}
	defer drv.Close()
	log := g.logger()
	if !progress {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	n := node.New(cfg, drv, log)
	var b proto.Benchmark
	err = n.WithSession(ctx, func(ctx context.Context) error {
		b, err = n.RunBenchmark(ctx, quick)
		return err
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "server unreachable (%v); benchmarking without network\n", err)
		b, err = n.RunBenchmark(ctx, quick)
	}
	return b, err
}

func printBench(w io.Writer, b proto.Benchmark) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	cat := b.Categories
	fmt.Fprintf(tw, "CPU\t%s, %d cores / %d threads\tsingle %.0f, multi %.0f units/s\t%s\n", b.CPU.Model, b.CPU.Cores, b.CPU.Threads, b.CPU.SingleScore, b.CPU.MultiScore, cat["cpu"])
	fmt.Fprintf(tw, "Memory\t%.1f GiB total, %.1f GiB available\t%.1f GB/s copy\t%s\n", float64(b.Memory.TotalMiB)/1024, float64(b.Memory.AvailableMiB)/1024, b.Memory.BandwidthMBps/1000, cat["memory"])
	disk := fmt.Sprintf("write %.0f MB/s, read %.0f MB/s", b.Disk.WriteMBps, b.Disk.ReadMBps)
	if b.Disk.SyncWriteP99Ms > 0 {
		disk += fmt.Sprintf(", flush p99 %.1f ms", b.Disk.SyncWriteP99Ms)
	}
	if b.Disk.SustainedWriteMBps > 0 {
		disk += fmt.Sprintf(", sustained %.0f MB/s", b.Disk.SustainedWriteMBps)
	}
	fmt.Fprintf(tw, "Disk\t%.0f GiB free (%s)\t%s\t%s\n", b.Disk.FreeGiB, b.Disk.Path, disk, cat["disk"])
	if b.Network.DownMbps > 0 {
		fmt.Fprintf(tw, "Network\tvia %s, %.2f ms\tdown %.0f Mbps, up %.0f Mbps\t%s\n", b.Network.Via, b.Network.LatencyMs, b.Network.DownMbps, b.Network.UpMbps, cat["network"])
	} else {
		fmt.Fprintf(tw, "Network\tnot measured (not connected)\t\t%s\n", cat["network"])
	}
	if len(b.GPUs) == 0 {
		fmt.Fprintf(tw, "GPU\tnone\t\t%s\n", cat["gpu"])
	}
	for _, gp := range b.GPUs {
		extra := ""
		if gp.Compute != "" {
			extra = ", compute " + gp.Compute
		}
		fmt.Fprintf(tw, "GPU\t%s (%s)\t%d MiB VRAM, driver %s%s\t%s\n", gp.Model, gp.Vendor, gp.VRAMMiB, gp.Driver, extra, cat["gpu"])
	}
	v := b.Virtualization
	q := v.QEMU
	if q == "" {
		q = "not found"
	}
	fmt.Fprintf(tw, "Virtualization\t%s (nested: %v)\tQEMU %s\t\n", v.Accel, v.Nested, q)
	tw.Flush()
	fmt.Fprintf(w, "\nScore %d / 1000 — tier %s  (took %.1fs)\n", b.Score, strings.ToUpper(b.Tier), float64(b.DurationMs)/1000)
}

func statusCmd(g *globals) *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "status",
		Short: "Show the node's connection, capacity, usage and VMs",
		RunE: func(c *cobra.Command, _ []string) error {
			cfg, err := g.config()
			if err != nil {
				return err
			}
			var st node.Status
			running, err := daemon(c.Context(), cfg, "GET", "/api/status", &st)
			if err != nil {
				return err
			}
			if !running {
				b, _ := node.LoadBenchmark(cfg.DataDir)
				st = node.Status{NodeID: cfg.NodeID, Name: cfg.NodeName(), Version: node.Version, Server: cfg.Server,
					Driver: cfg.Driver, OS: runtime.GOOS, Arch: runtime.GOARCH, DataDir: cfg.DataDir, Paused: cfg.Paused,
					Pause: cfg.EffectivePause(time.Now()), Schedule: cfg.Schedule, Benchmark: b, Capacity: cfg.Capacity(), Disk: node.MeasureDisk(*cfg)}
			}
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(st)
			}
			printStatus(os.Stdout, st, running, uiURL(cfg))
			return nil
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return c
}

func printStatus(w io.Writer, s node.Status, running bool, ui string) {
	id := s.NodeID
	if id == "" {
		id = "(not joined)"
	}
	fmt.Fprintf(w, "Node      %s  %s  v%s  %s/%s  driver %s\n", s.Name, id, strings.TrimPrefix(s.Version, "v"), s.OS, s.Arch, s.Driver)
	switch {
	case !running:
		fmt.Fprintf(w, "Daemon    not running\n")
	case s.Connection.Connected:
		fmt.Fprintf(w, "Server    %s  connected since %s, last heartbeat %s\n", s.Server, s.Connection.Since.Format(time.Kitchen), s.Connection.LastHeartbeat.Format(time.TimeOnly))
	default:
		fmt.Fprintf(w, "Server    %s  DISCONNECTED (%s)\n", s.Server, s.Connection.LastError)
	}
	if running {
		fmt.Fprintf(w, "UI        %s\n", ui)
	}
	if l := updateLine(s); l != "" {
		fmt.Fprintf(w, "Update    %s\n", l)
	}
	fmt.Fprintf(w, "Accepting %s\n", acceptLine(s))
	if s.Schedule != "" {
		fmt.Fprintf(w, "Schedule  %s\n", s.Schedule)
	}
	if running && (s.EarnedCredits != 0 || s.Earned24h != 0) {
		fmt.Fprintf(w, "Earned    %.2f credits (%.2f in the last 24 h)\n", s.EarnedCredits, s.Earned24h)
	}
	if s.Benchmark.Tier != "" {
		fmt.Fprintf(w, "Benchmark score %d, tier %s  %v\n", s.Benchmark.Score, s.Benchmark.Tier, readableMap(s.Benchmark.Categories))
	}
	u, cp := s.Usage, s.Capacity
	fmt.Fprintf(w, "Usage     %d/%d vCPU  %d/%d MiB  %d/%d sandboxes\n", u.VCPU, cp.VCPU, u.MemoryMiB, cp.MemoryMiB, u.VMs, cp.MaxSandboxes)
	if d := s.Disk; d.FreeBytes > 0 || d.UsedBytes > 0 || d.Full != "" {
		fmt.Fprintf(w, "Disk      %s\n", d)
		if d.Full != "" {
			fmt.Fprintf(w, "          FULL, no new sandboxes: %s\n", d.Full)
		}
	}
	if t := s.UploadTrouble; t != nil {
		l := fmt.Sprintf("%d FAILING since %s", t.Layers, t.Since.Local().Format("15:04"))
		if time.Now().Before(t.RetryAt) {
			l += ", next try " + t.RetryAt.Local().Format("15:04")
		}
		fmt.Fprintf(w, "Uploads   %s: %s\n", l, t.Error)
	}
	if d := s.DiskIO; d != nil {
		fmt.Fprintf(w, "Disk I/O  %s written, %s read in the last %s on %s (the whole disk, not only sandboxes)\n",
			decBytes(d.WrittenBytes), decBytes(d.ReadBytes), ioSpan(d.Seconds), d.Device)
	}
	if len(s.VMs) > 0 {
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "\nSANDBOX\tSTATE\tSIZE\tWRITTEN\tDIRECT")
		for _, v := range s.VMs {
			st := v.State
			if v.Paused != "" {
				st = "paused (" + v.Paused + ")"
			} else if v.Error != "" {
				st += " (" + v.Error + ")"
			}
			written := "-"
			if d := v.DiskIO; d != nil {
				written = decBytes(d.WrittenBytes) + " in " + ioSpan(d.Seconds)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s %dvCPU/%dMiB\t%s\t%v\n", v.SandboxID, st, v.Size.Name, v.Size.VCPU, v.Size.MemoryMiB, written, readableMap(v.Direct))
		}
		tw.Flush()
	}
	for _, t := range s.Transfers {
		fmt.Fprintf(w, "Transfer  %s %s %s  %d/%d bytes\n", t.Direction, t.Kind, t.ID, t.Bytes, t.Total)
	}
}

// decBytes prints a byte count in decimal units, as drive makers rate
// endurance (TBW).
func decBytes(b uint64) string {
	switch {
	case b >= 1e12:
		return fmt.Sprintf("%.2f TB", float64(b)/1e12)
	case b >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(b)/1e9)
	}
	return fmt.Sprintf("%.0f MB", float64(b)/1e6)
}

// ioSpan prints the time a DiskIO covers.
func ioSpan(sec int64) string {
	switch {
	case sec < 3600:
		return fmt.Sprintf("%d min", max(sec/60, 1))
	case sec < 48*3600:
		return fmt.Sprintf("%d h", (sec+1800)/3600)
	}
	return fmt.Sprintf("%d days", (sec+43200)/86400)
}

// updateLine says whether this build is current ("" when it is, or the
// server has not said yet).
func updateLine(s node.Status) string {
	if s.ServerOutdated {
		return "the server is older than this node supports: ask its operator to upgrade it"
	}
	u := s.Update
	if u == nil || u.State == compat.StateCurrent {
		return ""
	}
	cmd := u.Command
	if cmd == "" {
		cmd = "crowdvm-node update"
	}
	l := strings.ToUpper(u.State) + ": " + u.Message
	if u.State == compat.StateAvailable {
		l = fmt.Sprintf("%s is available (run %s)", u.Latest, cmd)
	}
	// Whether the daemon would install it by itself.
	if a := s.AutoUpdate; a != nil && a.Unavailable != "" {
		l += "; auto-update unavailable: " + a.Unavailable
		if u.State != compat.StateAvailable {
			l += "; run " + cmd
		}
	}
	return l
}

// acceptLine says whether the node takes new sandboxes, and why not.
func acceptLine(s node.Status) string {
	clock := func(t time.Time) string { return t.Local().Format("Mon 15:04") }
	switch {
	case s.Update != nil && s.Update.State == compat.StateOutdated:
		return "NO: crowdvm-node misses a required update (see Update)"
	case s.Evacuation != nil:
		return fmt.Sprintf("EVACUATING: sandboxes still here at %s are stopped and resumed on other nodes", clock(s.Evacuation.Deadline))
	case s.Offer == node.OfferOff:
		return "OFF (you turned sharing off). To share again, run crowdvm-node config set offer full"
	case s.Drained:
		return "DRAINED by you or an admin (no new sandboxes; crowdvm nodes undrain)"
	case s.Paused:
		return "PAUSED by you (no new sandboxes; crowdvm-node config set paused false)"
	case s.Pause.Paused && s.Pause.Reason == node.PauseHold:
		return "PAUSED until " + clock(s.Pause.Until) + " (hold)"
	case s.Pause.Paused:
		if s.Pause.Until.IsZero() {
			return "PAUSED (outside the schedule)"
		}
		return "PAUSED outside the schedule (offers again " + clock(s.Pause.Until) + ")"
	case !s.Pause.Until.IsZero():
		return "yes, until " + clock(s.Pause.Until)
	}
	return "yes"
}

func configCmd(g *globals) *cobra.Command {
	c := &cobra.Command{Use: "config", Short: "Get or set node settings (" + strings.Join(node.ConfigKeys, ", ") + ")"}
	c.AddCommand(&cobra.Command{
		Use:   "get [key]",
		Short: "Print one setting, or all of them",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			cfg, err := g.config()
			if err != nil {
				return err
			}
			if len(args) == 1 {
				v, err := cfg.Get(args[0])
				if err != nil {
					return err
				}
				fmt.Println(v)
				return nil
			}
			for _, k := range node.ConfigKeys {
				v, _ := cfg.Get(k)
				fmt.Printf("%-18s %s\n", k, v)
			}
			fmt.Printf("%-18s %s\n", "data-dir", cfg.DataDir)
			return nil
		},
	}, &cobra.Command{
		Use:   "set key value",
		Short: "Change a setting (capacity, pause and schedule keys apply at once; others after a restart)",
		Long: `Change a setting. While the daemon runs, the change goes through it: it
checks the value, saves only that key, and applies cpus, memory, disk,
max-sandboxes, offer, paused, schedule and schedule-hold at once. Other keys apply
after a restart (sandboxes keep running). Capacity keys accept "" for the default.

Set offer to full for the configured limits or half for half the CPUs and RAM.
Use off to stop sharing now or "off 10m" to give users 10 minutes to save work.
Sandboxes move to other machines. Files stay, but all processes end.
Sandboxes without snapshots are erased.

schedule: weekly windows in which the node offers, in local time, e.g.
  "mon-fri 19:00-08:00; sat,sun" (days: mon..sun, daily, weekdays, weekends).
schedule-hold: "offer" or "pause" until the schedule's next boundary, "" to clear.`,
		Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			cfg, err := g.config()
			if err != nil {
				return err
			}
			body, _ := json.Marshal(map[string]string{"key": args[0], "value": args[1]})
			var res struct {
				Applied bool `json:"applied"`
			}
			ran, err := daemonBody(c.Context(), cfg, "POST", "/api/config", string(body), &res)
			switch {
			case ran && err == nil:
				if res.Applied {
					fmt.Println("Applied.")
				} else {
					fmt.Println("Saved. Restart the node to apply it (sandboxes keep running).")
				}
				return nil
			case err != nil && ran:
				return err // e.g. an invalid value
			}
			// bugs-r12-opus 2: no verified daemon (not running, or nothing on
			// the UI port proved it holds the token): write the file ourselves
			// and never claim it applied. A daemon that holds the data dir but
			// did not answer keeps its own copy: don't rewrite the file under
			// it (bugs-r13-sonnet, code only).
			release, err := node.LockDataDir(cfg.DataDir)
			if err != nil {
				return fmt.Errorf("%w; it did not answer on the local page, so nothing was saved (try again, or restart it)", err)
			}
			defer release()
			if err := cfg.Set(args[0], args[1]); err != nil {
				return err
			}
			if err := cfg.Save(); err != nil {
				return err
			}
			fmt.Println("Saved. No running node confirmed it, so it applies at the next start.")
			return nil
		},
	})
	return c
}

func openCmd(g *globals) *cobra.Command {
	var printOnly bool
	c := &cobra.Command{
		Use:   "open",
		Short: "Open the node's local page, logged in to control it",
		Long: `Open the node's local page (pause, schedule, shared resources, what runs
here and what it earned) in the browser, logged in with the control token
in the data dir. Without the login the page is read-only.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			cfg, err := g.config()
			if err != nil {
				return err
			}
			if cfg.UIListen() == "off" {
				return errors.New("the local page is off (ui-addr off); turn it on with: crowdvm-node config set ui-addr \"\"")
			}
			if ran, _ := daemon(c.Context(), cfg, "GET", "/api/status", nil); !ran {
				// bugs-r12-opus 2: also when the UI port answers but isn't a node holding this ui-token.
				return errors.New("the node daemon is not running (or the UI port is not answered by a node with this data dir's control token); start it (crowdvm-node run, or the installed service) first")
			}
			if _, err := node.ReadUIToken(cfg.DataDir); err != nil {
				return fmt.Errorf("cannot read the control token (%w); run this as the user who owns %s", err, cfg.DataDir)
			}
			var lc struct {
				Code string `json:"code"`
			}
			if _, err := daemonBody(c.Context(), cfg, "POST", "/api/login-code", "", &lc); err != nil {
				if daemonStatus(err) == 401 {
					return errors.New("the running node has another control token (was ui-token deleted?); restart the node, then run this again")
				}
				return err
			}
			u := uiURL(cfg) + "/login?c=" + lc.Code
			if printOnly || openBrowser(u) != nil {
				fmt.Println("Open this link on this machine within a minute (it logs you in once):")
			} else {
				fmt.Println("Opened the node's page. If no browser appeared, open this link on this machine:")
			}
			fmt.Println(u)
			return nil
		},
	}
	c.Flags().BoolVar(&printOnly, "print", false, "only print the login link")
	return c
}

// openBrowser opens url in the desktop's default browser.
func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return errors.New("no desktop session")
		}
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}

func installServiceCmd(g *globals) *cobra.Command {
	var noStart, dry, logonTask bool
	c := &cobra.Command{
		Use:   "install-service",
		Short: "Run the node in the background (systemd user unit; Windows service, or a logon task with --logon-task)",
		RunE: func(c *cobra.Command, _ []string) error {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			if exe, err = filepath.EvalSymlinks(exe); err != nil {
				return err
			}
			args := []string{"run"}
			// A Windows service runs as LocalSystem, whose default data dir
			// is not this user's: always name it.
			if g.dataDir != node.DefaultDataDir() || (runtime.GOOS == "windows" && !logonTask) {
				dir, err := filepath.Abs(g.dataDir)
				if err != nil {
					return err
				}
				args = append(args, "--data-dir", dir)
			}
			return service.Install(service.Options{Exe: exe, Args: args, NoStart: noStart, DryRun: dry, LogonTask: logonTask}, os.Stdout)
		},
	}
	c.Flags().BoolVar(&noStart, "no-start", false, "install only, don't enable/start now")
	c.Flags().BoolVar(&dry, "dry-run", false, "print what would be installed")
	c.Flags().BoolVar(&logonTask, "logon-task", false, "Windows: start at your logon with a scheduled task (no elevation) instead of a service")
	return c
}

func uninstallServiceCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall-service",
		Short: "Stop and remove the background service",
		RunE:  func(*cobra.Command, []string) error { return service.Uninstall(os.Stdout) },
	}
}

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Run: func(*cobra.Command, []string) {
			fmt.Printf("crowdvm-node %s %s/%s %s\n", node.Version, runtime.GOOS, runtime.GOARCH, runtime.Version())
		},
	}
}

func readableMap(m map[string]string) string {
	pairs := make([]string, 0, len(m))
	for k, v := range m {
		pairs = append(pairs, k+"="+v)
	}
	sort.Strings(pairs)
	if len(pairs) == 0 {
		return "-"
	}
	return strings.Join(pairs, ", ")
}

// shellArg quotes s for a copy-and-paste command line when it needs it.
func shellArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t'\"$`\\;&|<>()*?!#~") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
