package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/crowdvm/crowdvm/internal/client"
	"github.com/spf13/cobra"
)

// sandboxFlags are shared by new, resume, fork and run.
type sandboxFlags struct {
	typ, environment       string
	ttl                    int
	noAutoStop, noEnv      bool
	snapshots, noSnapshots bool
	noMonitor              bool
	failFast, newKey       bool
	spare                  bool
	env, labels            []string
	// placement (CrowdVM extension)
	wholeGPU, nested       bool
	gpu                    string // shared
	node, minTier          string
	nodeLabels, categories []string
}

// placement returns the placement flags, or nil when none was given.
// placement reads the flags; on stderr it says what the chosen GPU means.
func (a *App) placement(s *sandboxFlags) (*client.Placement, error) {
	p, err := s.placement()
	switch {
	case err != nil || p == nil:
	case p.GPU:
		fmt.Fprintln(a.Err, "crowdvm: --whole-gpu may wait hours and force other sandboxes to move. Even idle, your sandbox blocks the GPU until you stop or delete it. Delete it right after the CUDA job or benchmark. For rendering, use --gpu.")
	case p.SharedGPU != "":
		fmt.Fprintln(a.Err, "crowdvm: --gpu shares a GPU ("+map[bool]string{true: "OpenGL only", false: "Vulkan and OpenGL"}[p.SharedGPU == "opengl"]+", no CUDA). Speed and video memory vary. For CUDA use --whole-gpu.")
	}
	return p, err
}

func (s *sandboxFlags) placement() (*client.Placement, error) {
	labels, err := parseKV("--node-label", s.nodeLabels)
	if err != nil {
		return nil, err
	}
	cats, err := parseKV("--category", s.categories)
	if err != nil {
		return nil, err
	}
	p := &client.Placement{GPU: s.wholeGPU, SharedGPU: s.gpu, Nested: s.nested, Node: s.node, MinTier: s.minTier, Labels: labels, Categories: cats}
	if !p.GPU && p.SharedGPU == "" && !p.Nested && p.Node == "" && p.MinTier == "" && len(labels) == 0 && len(cats) == 0 {
		return nil, nil
	}
	return p, nil
}

func parseKV(flag string, kvs []string) (map[string]string, error) {
	if len(kvs) == 0 {
		return nil, nil
	}
	m := map[string]string{}
	for _, kv := range kvs {
		for _, part := range strings.Split(kv, ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok || k == "" {
				return nil, usagef("%s wants KEY=VALUE, got %q", flag, part)
			}
			m[k] = v
		}
	}
	return m, nil
}

func (s *sandboxFlags) bind(cmd *cobra.Command, lifecycle bool) {
	f := cmd.Flags()
	f.StringVar(&s.typ, "type", "", "machine size: small, default, large, xlarge, or custom <vcpu>c<GiB>g like 8c10g")
	f.StringVar(&s.environment, "environment", "", "environment to start from (see: crowdvm env list)")
	f.StringArrayVarP(&s.env, "env", "e", nil, "per-sandbox variable KEY=VALUE (repeatable)")
	f.BoolVar(&s.noEnv, "no-env", false, "give the sandbox none of your secrets")
	f.BoolVar(&s.failFast, "fail-fast", false, "fail with no_ready_machine instead of waiting for capacity")
	for _, name := range []string{"gpu", "shared-gpu"} { // the second is its name before 0.1.18
		f.StringVar(&s.gpu, name, "", "placement: render on a shared GPU (no CUDA). "+
			"Use --gpu for Vulkan and OpenGL or --gpu=opengl for OpenGL alone (more nodes)")
		f.Lookup(name).NoOptDefVal = "vulkan"
	}
	f.Lookup("shared-gpu").Hidden = true
	f.BoolVar(&s.wholeGPU, "whole-gpu", false, "placement: reserve a GPU only for CUDA or benchmarks that need repeatable speed. "+
		"May wait hours and displace other sandboxes. Blocks others even when idle until you stop or delete the sandbox")
	f.BoolVar(&s.nested, "nested", false, "placement: run on a node with nested virtualization (KVM inside the sandbox)")
	f.StringVar(&s.node, "node", "", "placement: run on this node (id or name, see: crowdvm nodes)")
	f.StringArrayVar(&s.nodeLabels, "node-label", nil, "placement: node label KEY=VALUE that must match (repeatable)")
	f.StringVar(&s.minTier, "min-tier", "", "placement: minimum node tier: bronze, silver, gold or platinum")
	f.StringArrayVar(&s.categories, "category", nil, "placement: minimum benchmark level DIM=LEVEL, e.g. cpu=high (low|medium|high|extreme; repeatable)")
	if lifecycle {
		f.IntVar(&s.ttl, "ttl", 3600, "seconds until auto-stop, counted from start")
		f.BoolVar(&s.noAutoStop, "no-auto-stop", false, "never stop automatically")
	}
}

// bindLabels: --label on the commands that create a sandbox.
func (s *sandboxFlags) bindLabels(cmd *cobra.Command) {
	cmd.Flags().StringArrayVar(&s.labels, "label", nil, "label KEY=VALUE (repeatable; added to CROWDVM_LABEL)")
}

// bindNewKey: --new-key on the commands that copy a sandbox's disk.
func (s *sandboxFlags) bindNewKey(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&s.newKey, "new-key", false, "give the copy a disk key of its own instead of the source's (see the security guide): "+
		"its first start re-encrypts the whole disk, which takes a while. Encrypted disks only; ignored for others")
}

// snapshotsReq: nil leaves snapshots to the account default.
func (s *sandboxFlags) snapshotsReq() *bool {
	if s.snapshots || s.noSnapshots {
		return boolPtr(s.snapshots)
	}
	return nil
}

func (s *sandboxFlags) bindData(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&s.noSnapshots, "no-snapshots", false, "never snapshot; stopping erases the sandbox")
	cmd.Flags().BoolVar(&s.snapshots, "snapshots", false, "snapshot even when your account default is off (crowdvm config get snapshots)")
	cmd.MarkFlagsMutuallyExclusive("snapshots", "no-snapshots")
	cmd.Flags().BoolVar(&s.noMonitor, "no-monitoring", false, "keep no command output, process list or metrics")
}

func (a *App) newCmd() *cobra.Command {
	var sf sandboxFlags
	var setupFile, from, name, visibility, fleet string
	var count int
	var personal, noWait bool
	var hosts, files []string
	cmd := &cobra.Command{
		Use:   "new",
		Short: "Create a sandbox and wait until it is ready",
		Long: `Create a sandbox. With --json, prints one JSON object per line:
{"event":"created",...}, {"event":"state",...} and finally {"event":"ready","id":...}.`,
		Example: `  crowdvm new --type 8c4g --ttl 7200
  crowdvm new --from web-stack --host 3000 --file workspace/.env=./session.env
  crowdvm new --name driver --ttl 28800 --fleet prefix=farm-,max=4,ttl=8h
  id=$(crowdvm new --json | jq -r 'select(.event=="ready") | .id')`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			env, err := parseEnv(sf.env)
			if err != nil {
				return err
			}
			labels, err := a.newLabels(sf.labels)
			if err != nil {
				return err
			}
			req := &client.CreateSandboxRequest{
				Type: sf.typ, TTLSeconds: ttlFor(cmd, sf.ttl, sf.noAutoStop), Env: env, Environment: sf.environment, Labels: labels,
				NoEnv: sf.noEnv, FailFast: sf.failFast, Name: name, Visibility: visibility, From: from, NewDiskKey: sf.newKey, Project: projectHash(), Spare: sf.spare,
			}
			if sf.newKey && from == "" {
				return usagef("--new-key needs --from (a new sandbox from the base image always gets its own key)")
			}
			if req.Fleet, err = parseFleet(fleet); err != nil {
				return err
			}
			req.Snapshots = sf.snapshotsReq()
			if sf.noMonitor {
				req.Monitoring = boolPtr(false)
			}
			if req.Placement, err = a.placement(&sf); err != nil {
				return err
			}
			if count > 1 {
				if from == "" {
					return usagef("--count needs --from")
				}
				if sf.failFast || len(hosts) > 0 {
					return usagef("--count cannot be combined with --fail-fast or --host")
				}
				req.Count = count
			}
			if personal {
				c.Org = ""
				req.Org = "personal"
			}
			if setupFile != "" {
				b, err := os.ReadFile(setupFile)
				if err != nil {
					return err
				}
				if len(b) > 64<<10 {
					return usagef("--setup-file is larger than 64KB")
				}
				req.SetupScript = string(b)
			}
			for _, h := range hosts {
				hp, err := parseHostFlag(h)
				if err != nil {
					return err
				}
				req.HostedPorts = append(req.HostedPorts, hp)
			}
			for _, f := range files {
				dst, src, ok := strings.Cut(f, "=")
				if !ok || dst == "" || src == "" {
					return usagef("--file wants SANDBOX_PATH=LOCAL_FILE, got %q", f)
				}
				b, err := os.ReadFile(src)
				if err != nil {
					return err
				}
				req.Files = append(req.Files, client.FileSpec{Path: dst, Content: string(b), Encoding: "utf8"})
			}
			res, err := c.CreateSandbox(cmd.Context(), req, "")
			if err != nil {
				return err
			}
			if err := spareIgnored(cmd.Context(), c, req, res); err != nil {
				return err
			}
			if req.Count > 1 || len(res.Sandboxes) > 1 {
				for _, s := range res.Sandboxes {
					if a.jsonOut {
						a.emit(map[string]any{"event": "created", "id": s.ID, "state": displayState(s.State), "sandbox": s})
					} else {
						a.printf("%s\t%s\n", s.ID, displayState(s.State))
					}
				}
				return fleetIgnored(req, res, "the sandboxes were", "them")
			}
			sb := res.Sandbox
			if sb == nil && len(res.Sandboxes) == 1 {
				sb = &res.Sandboxes[0]
			}
			if sb == nil {
				return fmt.Errorf("the server returned no sandbox")
			}
			a.setCurrent(sb.ID)
			if err := fleetIgnored(req, res, "sandbox "+sb.ID+" was", sb.ID); err != nil {
				_ = a.announce(cmd, c, sb, res.HostedPorts, "", true)
				return err
			}
			return a.announce(cmd, c, sb, res.HostedPorts, createHint(res.SizeHint), noWait)
		},
	}
	sf.bind(cmd, true)
	sf.bindData(cmd)
	sf.bindNewKey(cmd)
	sf.bindLabels(cmd)
	sf.bindSpare(cmd)
	f := cmd.Flags()
	f.StringVar(&setupFile, "setup-file", "", "local shell script to run once after the sandbox is ready (64KB)")
	f.StringVar(&from, "from", "", "start from a saved snapshot name or share code")
	f.IntVar(&count, "count", 1, "with --from: create this many sandboxes at once")
	f.BoolVar(&personal, "personal", false, "bill your personal account even when an org is active")
	f.StringVar(&name, "name", "", "display name")
	f.StringVar(&visibility, "visibility", "", "org sandboxes: private or shared")
	f.StringArrayVar(&hosts, "host", nil, "host PORT (private URL) or PORT:public (repeatable)")
	f.StringArrayVar(&files, "file", nil, "write SANDBOX_PATH=LOCAL_FILE before ready (repeatable)")
	f.BoolVar(&noWait, "no-wait", false, "return after the create is accepted")
	f.StringVar(&fleet, "fleet", "", "let the sandbox's own key (CROWDVM_API_KEY) create and manage these sandboxes: "+fleetHelp)
	return cmd
}

func parseHostFlag(h string) (client.HostPortRequest, error) {
	port, mode, _ := strings.Cut(h, ":")
	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 || n > 65535 {
		return client.HostPortRequest{}, usagef("--host wants PORT or PORT:public, got %q", h)
	}
	hp := client.HostPortRequest{Port: n}
	switch mode {
	case "", "private":
	case "public":
		hp.Public = true
	case "localhost":
		hp.Localhost = true
	default:
		return hp, usagef("--host: unknown mode %q (use public)", mode)
	}
	return hp, nil
}

// announce prints the created event, waits for ready (unless noWait) and
// prints the ready event.
func (a *App) announce(cmd *cobra.Command, c *client.Client, sb *client.Sandbox, ports []client.HostedPort, hint string, noWait bool) error {
	created := map[string]any{"event": "created", "id": sb.ID, "state": displayState(sb.State), "sandbox": sb}
	if len(ports) > 0 {
		created["hostedPorts"] = ports
	}
	if hint != "" {
		created["hint"] = hint
	}
	if a.jsonOut {
		a.emit(created)
	} else {
		a.printf("%s\n", sb.ID)
		a.info("created %s (%s)\n", sb.ID, displayState(sb.State))
		if sb.Snapshots != nil && !*sb.Snapshots {
			a.info("  snapshots off: stopping it (also the TTL auto-stop) erases it\n")
		}
		for _, p := range ports {
			if p.URL != "" {
				a.info("  port %d → %s\n", p.Port, p.URL)
			}
		}
		if hint != "" {
			a.info("  %s\n", hint)
		}
	}
	if noWait {
		return nil
	}
	ready, err := a.waitReady(cmd.Context(), c, sb.ID, sb.State)
	if err != nil {
		return err
	}
	if a.jsonOut {
		a.emit(map[string]any{"event": "ready", "id": ready.ID, "state": displayState(ready.State), "ip": ready.IP, "sandbox": ready})
	} else {
		// The bare id last: agents write id=$(crowdvm new 2>&1 | tail -1).
		a.info("%s: ready\n%s\n", ready.ID, ready.ID)
	}
	return nil
}

func (a *App) listCmd() *cobra.Command {
	var filter string
	var all bool
	var labels []string
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List your sandboxes (default: up or running)",
		Long: `List sandboxes. --filter takes state group letters:
  r up/running (ready, cloning, idle, running)   s stopped   p pending
  t stopping   e error.  Combine them (--filter sr), or use --all.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			if filter == "" {
				filter = "r"
			}
			lm, err := parseKV("--label", labels)
			if err != nil {
				return err
			}
			var opts client.ListSandboxesOptions
			for k, v := range lm {
				opts.Label = append(opts.Label, k+"="+v)
			}
			list, err := c.ListAllSandboxes(cmd.Context(), opts)
			if err != nil {
				return err
			}
			rows := []client.Sandbox{}
			hidden := map[rune]int{} // not shown and not stopped: worth a hint
			for _, s := range list {
				if g := stateGroup(s.State); all || strings.ContainsRune(filter, g) {
					rows = append(rows, s)
				} else if g != 's' {
					hidden[g]++
				}
			}
			// A sandbox that is starting, stopping or failed is still yours to
			// deal with: say it is there (field test: an error vanished from ls).
			defer func() {
				var parts []string
				var letters string
				for _, g := range []struct {
					r    rune
					what string
				}{{'p', "starting"}, {'t', "stopping"}, {'e', "with an error"}} {
					if n := hidden[g.r]; n > 0 {
						parts = append(parts, fmt.Sprintf("%d %s", n, g.what))
						letters += string(g.r)
					}
				}
				if len(parts) > 0 && !a.jsonOut {
					a.info("also %s: crowdvm ls --filter %s\n", strings.Join(parts, ", "), letters)
				}
			}()
			if a.jsonOut {
				a.emit(map[string]any{"sandboxes": rows})
				return nil
			}
			var t [][]string
			header := "ID\tSTATE\tTYPE\tNAME\tCREATED\t"
			showLabels := slices.ContainsFunc(rows, func(s client.Sandbox) bool { return len(s.Labels) > 0 })
			if showLabels {
				header = "ID\tSTATE\tTYPE\tNAME\tCREATED\tLABELS\t"
			}
			for _, s := range rows {
				vis := ""
				if s.Visibility != "" && s.Team != nil {
					vis = s.Visibility
				}
				row := []string{s.ID, stateAndHealth(s), s.Type, s.Name, ago(s.CreatedAt)}
				if showLabels {
					row = append(row, formatLabels(s.Labels))
				}
				t = append(t, append(row, vis))
			}
			if len(t) == 0 {
				if all {
					a.info("no sandboxes\n")
				} else {
					a.info("no sandboxes (try --all)\n")
				}
				return nil
			}
			table(a.Out, header, t)
			return nil
		},
	}
	cmd.Flags().StringVar(&filter, "filter", "", "state groups: r, s, p, t, e (combine letters)")
	cmd.Flags().BoolVar(&all, "all", false, "include every state")
	cmd.Flags().StringArrayVar(&labels, "label", nil, "only sandboxes with label KEY=VALUE (repeatable)")
	return cmd
}

func stateGroup(s string) rune {
	switch s {
	case "ready", "cloning", "idle", "running":
		return 'r'
	case "archived":
		return 's'
	case "init", "provisioning", "provisioned":
		return 'p'
	case "archiving":
		return 't'
	case "error", "cancelled":
		return 'e'
	}
	return '?'
}

func (a *App) infoCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "info [ID]",
		Aliases: []string{"get", "show", "inspect"}, // what agents try first
		Short:   "Show one sandbox: state, size, IP, desktop, TTL",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, id, err := a.clientAndID(arg0(args))
			if err != nil {
				return err
			}
			s, err := c.GetSandbox(cmd.Context(), id)
			if err != nil {
				return err
			}
			// Boat's shape: {"sandbox": {...}} with the CLI's state names, so
			// `jq -r .sandbox.state` loops wait for "stopped" as documented.
			var m map[string]any
			b, _ := json.Marshal(s)
			_ = json.Unmarshal(b, &m)
			if st, ok := m["state"].(string); ok {
				m["state"] = displayState(st)
			}
			return a.result(map[string]any{"sandbox": m}, func() { a.printSandbox(s) })
		},
	}
}

func arg0(args []string) string {
	if len(args) > 0 {
		return args[0]
	}
	return ""
}

// stateAndHealth is the sandbox's state and, when something is wrong, what.
func stateAndHealth(s client.Sandbox) string {
	switch {
	case strings.HasPrefix(s.HealthReason, "node_disk_"):
		return "paused (" + s.HealthReason + ")"
	case s.Health == "degraded":
		return displayState(s.State) + " (degraded: " + s.HealthReason + ")"
	}
	return displayState(s.State)
}

func (a *App) printSandbox(s *client.Sandbox) {
	line := func(k string, v any) {
		if str := fmt.Sprint(v); str != "" && str != "<nil>" {
			a.printf("%-11s%s\n", k+":", str)
		}
	}
	line("id", s.ID)
	line("name", s.Name)
	line("state", stateAndHealth(*s))
	if s.WaitingForCapacity {
		line("waiting", "for capacity (waitingForCapacity: true)")
	}
	line("message", s.StatusMessage)
	if s.Error != "" {
		line("error", s.Error)
	}
	size := s.Type
	if s.VCPU > 0 {
		size += fmt.Sprintf(" (%d vCPU, %d GB)", s.VCPU, s.MemoryGB)
	}
	line("type", size)
	line("labels", formatLabels(s.Labels))
	line("node", s.Node)
	line("ip", s.IP)
	line("ssh", s.SSHEndpoint)
	line("url", s.URL)
	if s.DesktopAvailable {
		line("desktop", "available (crowdvm desktop "+s.ID+")")
	}
	switch {
	case s.TTLSeconds == nil && isUp(s.State):
		line("auto-stop", "off")
	case s.ArchiveAfter != "":
		line("auto-stop", s.ArchiveAfter+" ("+ago(s.ArchiveAfter)+")")
	}
	line("snapshot", s.SnapshotCompletedAt)
	if s.Team != nil {
		line("org", fmt.Sprintf("%v (%s)", s.Team["name"], s.Visibility))
	}
	if s.Environment != "" {
		v := s.Environment
		if s.EnvironmentVersion != nil {
			v += fmt.Sprintf(" v%d", *s.EnvironmentVersion)
		}
		line("env", v)
	}
	if s.SetupStatus != "" {
		v := s.SetupStatus
		if s.SetupError != "" {
			v += ": " + s.SetupError
		}
		line("setup", v)
	}
	if s.LastReboot != nil {
		line("rebooted", fmt.Sprintf("%v (%v)", s.LastReboot["at"], s.LastReboot["reason"]))
	}
	if s.Stop != nil && s.Stop.Status != "completed" {
		line("stop", s.Stop.ID+" "+s.Stop.Status+" "+s.Stop.Error)
	}
	line("created", s.CreatedAt)
}

func (a *App) renameCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rename ID NAME",
		Short: "Rename a sandbox",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, id, err := a.clientAndID(args[0])
			if err != nil {
				return err
			}
			s, err := c.UpdateSandbox(cmd.Context(), id, &client.UpdateSandboxRequest{Name: args[1]})
			if err != nil {
				return err
			}
			return a.result(s, func() { a.printf("%s renamed to %q\n", id, args[1]) })
		},
	}
}

func (a *App) subdomainCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "subdomain ID LABEL",
		Short: "Set the DNS label of a sandbox's hosted URLs (<label>-<port>.<domain>)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, id, err := a.clientAndID(args[0])
			if err != nil {
				return err
			}
			s, err := c.UpdateSandbox(cmd.Context(), id, &client.UpdateSandboxRequest{Subdomain: args[1]})
			if err != nil {
				return err
			}
			return a.result(s, func() { a.printf("%s: subdomain %s\n", id, args[1]) })
		},
	}
}

func (a *App) extendCmd() *cobra.Command {
	var hours float64
	var ttl int
	var off bool
	cmd := &cobra.Command{
		Use:   "extend ID",
		Short: "Set the auto-stop timer of a running sandbox (from now)",
		Example: `  crowdvm extend bx_f7k2q9hd --hours 12
  crowdvm extend bx_f7k2q9hd --no-auto-stop`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, id, err := a.clientAndID(args[0])
			if err != nil {
				return err
			}
			var t *client.TTL
			switch {
			case off:
				t = client.NoAutoStop()
			case cmd.Flags().Changed("ttl"):
				t = client.TTLSeconds(ttl)
			case cmd.Flags().Changed("hours"):
				t = client.TTLSeconds(int(hours * 3600))
			default:
				return usagef("give --hours, --ttl or --no-auto-stop")
			}
			s, err := c.UpdateSandbox(cmd.Context(), id, &client.UpdateSandboxRequest{TTLSeconds: t})
			if err != nil {
				return err
			}
			return a.result(s, func() {
				if off {
					a.printf("%s: auto-stop off\n", id)
				} else {
					a.printf("%s: stops %s\n", id, firstNonEmpty(s.ArchiveAfter, "later"))
				}
			})
		},
	}
	cmd.Flags().Float64Var(&hours, "hours", 0, "hours from now")
	cmd.Flags().IntVar(&ttl, "ttl", 0, "seconds from now")
	cmd.Flags().BoolVar(&off, "no-auto-stop", false, "keep running until stopped")
	return cmd
}

func (a *App) stopCmd() *cobra.Command {
	var force, wait bool
	var status string
	cmd := &cobra.Command{
		Use:   "stop ID",
		Short: "Stop a sandbox: snapshot its disk, then free the machine",
		Long: `Stop a sandbox: snapshot its disk, then free the machine.
With CROWDVM_LABEL set, it refuses a sandbox without those labels; run it as
'CROWDVM_LABEL= crowdvm stop ID' to stop such a sandbox anyway.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, id, err := a.clientAndID(args[0])
			if err != nil {
				return err
			}
			if status != "" {
				op, err := c.GetStop(cmd.Context(), id, status)
				if err != nil {
					return err
				}
				return a.result(map[string]any{"id": id, "operation": op}, func() {
					a.printf("%s %s", op.ID, op.Status)
					if op.Error != "" {
						a.printf(": %s", op.Error)
					}
					a.printf("\n")
				})
			}
			if err := a.guardLabels(cmd.Context(), c, id, "To stop it anyway: CROWDVM_LABEL= crowdvm stop "+id); err != nil {
				return err
			}
			hint := endHintFor(cmd.Context(), c, id)
			res, err := c.StopSandbox(cmd.Context(), id, force)
			if err != nil {
				return err
			}
			op := firstOp(res)
			out := map[string]any{"event": "stopping", "id": id, "state": "stopping"}
			if op != nil {
				out["operation"] = op
			}
			if res.Message != "" {
				out["message"] = res.Message
			}
			if hint != "" {
				out["hint"] = hint
			}
			if a.jsonOut {
				a.emit(out)
			} else {
				a.printf("%s: stopping", id)
				if op != nil {
					a.printf(" (%s)", op.ID)
				}
				a.printf("\n")
				if res.Message != "" {
					a.info("%s\n", res.Message)
				}
				if hint != "" {
					a.info("%s\n", hint)
				}
			}
			if !wait {
				return nil
			}
			for {
				s, err := c.GetSandbox(cmd.Context(), id)
				if err != nil {
					return err
				}
				if s.State == "archived" || s.State == "error" {
					return a.result(map[string]any{"event": "stopped", "id": id, "state": displayState(s.State)}, func() {
						a.printf("%s: %s\n", id, displayState(s.State))
					})
				}
				if err := sleepCtx(cmd.Context(), a.Poll); err != nil {
					return err
				}
			}
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "stop now and keep only the last successful snapshot (loses newer data)")
	cmd.Flags().StringVar(&status, "status", "", "show the status of a stop operation id")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait until the sandbox is stopped")
	cmd.Flags().BoolP("yes", "y", false, "accepted for symmetry with delete; stop never asks")
	return cmd
}

func firstOp(r *client.SandboxAction) *client.StopOperation {
	if r.Operation != nil {
		return r.Operation
	}
	if r.Stop != nil {
		return r.Stop
	}
	if r.Sandbox != nil {
		return r.Sandbox.Stop
	}
	return nil
}

func (a *App) resumeCmd() *cobra.Command {
	var sf sandboxFlags
	var noWait bool
	cmd := &cobra.Command{
		Use:   "resume ID",
		Short: "Resume a stopped sandbox from its last snapshot",
		Long: `Resume a stopped sandbox (on any node with room) and wait until it runs
commands. --type, --environment and --no-env change a stopped sandbox.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, id, err := a.clientAndID(args[0])
			if err != nil {
				return err
			}
			env, err := parseEnv(sf.env)
			if err != nil {
				return err
			}
			pl, err := a.placement(&sf)
			if err != nil {
				return err
			}
			req := &client.ResumeRequest{
				FailFast: sf.failFast, Type: sf.typ, Env: env, Environment: sf.environment, NoEnv: sf.noEnv,
				TTLSeconds: ttlFor(cmd, sf.ttl, sf.noAutoStop), Placement: pl,
			}
			res, err := c.ResumeSandbox(cmd.Context(), id, req)
			// `crowdvm stop` returns before the disk is saved. A resume that
			// changes the sandbox (size, placement, ...) or uses a fleet key
			// waits for that.
			for waited := false; client.IsCode(err, "sandbox_stopping") && !sf.failFast; waited = true {
				if e, _ := client.AsError(err); !e.Retryable() {
					break
				}
				if !waited {
					a.info("%s: waiting for the stop to finish\n", id)
				}
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-time.After(3 * time.Second):
				}
				res, err = c.ResumeSandbox(cmd.Context(), id, req)
			}
			if err != nil {
				return err
			}
			if a.jsonOut {
				a.emit(map[string]any{"event": "resuming", "id": id, "status": res.Status, "message": res.Message})
			} else {
				a.info("%s: resuming\n", id)
				if res.Message != "" {
					a.info("%s\n", res.Message)
				}
			}
			if noWait {
				return nil
			}
			s, err := a.waitReady(cmd.Context(), c, id, "")
			if err != nil {
				return err
			}
			return a.result(map[string]any{"event": "ready", "id": id, "state": displayState(s.State), "ip": s.IP, "sandbox": s}, func() {
				a.printf("%s: ready\n", id)
			})
		},
	}
	sf.bind(cmd, true)
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "return when the resume is accepted")
	return cmd
}

func (a *App) forkCmd() *cobra.Command {
	var sf sandboxFlags
	var wait bool
	var name string
	cmd := &cobra.Command{
		Use:   "fork ID",
		Short: "Copy a sandbox from its latest snapshot into a new one",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, id, err := a.clientAndID(args[0])
			if err != nil {
				return err
			}
			env, err := parseEnv(sf.env)
			if err != nil {
				return err
			}
			labels, err := a.newLabels(sf.labels)
			if err != nil {
				return err
			}
			req := &client.ForkRequest{FailFast: sf.failFast, Env: env, Labels: labels, Type: sf.typ, Environment: sf.environment,
				NoEnv: sf.noEnv, TTLSeconds: ttlFor(cmd, sf.ttl, sf.noAutoStop), Name: name, NewDiskKey: sf.newKey}
			req.Snapshots = sf.snapshotsReq()
			if sf.noMonitor {
				req.Monitoring = boolPtr(false)
			}
			if req.Placement, err = a.placement(&sf); err != nil {
				return err
			}
			res, err := c.ForkSandbox(cmd.Context(), id, req, "")
			if err != nil {
				return err
			}
			sb := res.Sandbox
			if sb == nil {
				sb = &client.Sandbox{ID: res.ID, State: "provisioning"}
			}
			if sb.ID == "" {
				sb.ID = res.ID
			}
			a.setCurrent(sb.ID)
			return a.announce(cmd, c, sb, nil, "", !wait)
		},
	}
	sf.bind(cmd, true)
	sf.bindData(cmd)
	sf.bindNewKey(cmd)
	sf.bindLabels(cmd)
	cmd.Flags().BoolVar(&wait, "wait", false, "wait until the fork is ready")
	cmd.Flags().StringVar(&name, "name", "", "display name of the fork")
	return cmd
}

func (a *App) recoverCmd() *cobra.Command {
	return a.simpleAction("recover ID", "Power-cycle the machine of a sandbox that does not respond", "recovering",
		func(c *client.Client, cmd *cobra.Command, id string) (*client.SandboxAction, error) {
			return c.RecoverSandbox(cmd.Context(), id)
		})
}

func (a *App) shareCmd(share bool) *cobra.Command {
	if share {
		return a.simpleAction("share ID", "Let every org member use this sandbox", "shared",
			func(c *client.Client, cmd *cobra.Command, id string) (*client.SandboxAction, error) {
				return c.ShareSandbox(cmd.Context(), id)
			})
	}
	return a.simpleAction("unshare ID", "Make an org sandbox private to you", "private",
		func(c *client.Client, cmd *cobra.Command, id string) (*client.SandboxAction, error) {
			return c.UnshareSandbox(cmd.Context(), id)
		})
}

func (a *App) simpleAction(use, short, word string, fn func(*client.Client, *cobra.Command, string) (*client.SandboxAction, error)) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, id, err := a.clientAndID(args[0])
			if err != nil {
				return err
			}
			res, err := fn(c, cmd, id)
			if err != nil {
				return err
			}
			if res.ID == "" {
				res.ID = id
			}
			return a.result(res, func() {
				a.printf("%s: %s\n", id, firstNonEmpty(res.Status, word))
				if res.RestartRequired {
					a.printf("note: %s\n", firstNonEmpty(res.Message, "the change takes effect after `crowdvm stop` and `crowdvm resume`"))
				}
			})
		},
	}
}

// deleteWait is how long delete waits for the end of the deletion: mostly
// enough for the machine to be gone, so that its place is free for a
// `new --fail-fast` right after (a var so tests can shorten it).
var deleteWait = 10 * time.Second

func (a *App) deleteCmd() *cobra.Command {
	var yes, wait, noWait bool
	cmd := &cobra.Command{
		Use:     "delete ID",
		Aliases: []string{"rm"},
		Short:   "Permanently delete a sandbox and its snapshots",
		Long: `Permanently delete a sandbox and the snapshots only it uses. This cannot be
undone; to keep the data, use 'crowdvm stop'. Scripts must pass --yes.
The server does the work, also without this command: it waits up to 10 seconds
for the end, so that the place is free for a new sandbox. --wait waits longer,
--no-wait not at all.
With CROWDVM_LABEL set, it refuses a sandbox without those labels
(CROWDVM_LABEL= crowdvm delete ID goes ahead anyway).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, id, err := a.clientAndID(args[0])
			if err != nil {
				return err
			}
			if err := a.guardLabels(cmd.Context(), c, id, "To delete it anyway: CROWDVM_LABEL= crowdvm delete "+id+" --yes"); err != nil {
				return err
			}
			if err := a.confirm(yes, fmt.Sprintf("Permanently delete %s and its snapshots?", id)); err != nil {
				return err
			}
			hint := endHintFor(cmd.Context(), c, id)
			op, err := c.DeleteSandbox(cmd.Context(), id)
			if err != nil {
				return err
			}
			a.forgetSandbox(id)
			out := map[string]any{"event": "deleting", "id": id, "operation": op}
			if hint != "" {
				out["hint"] = hint
			}
			err = a.result(out, func() {
				a.printf("%s: deleting (%s)\n", id, op.ID)
				if hint != "" {
					a.info("%s\n", hint)
				}
			})
			if noWait || err != nil || op.ID == "" {
				return err
			}
			limit := deleteWait
			if wait {
				limit = 10 * time.Minute
			}
			return a.followDeletion(cmd.Context(), c, op, limit)
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait up to 10 minutes until all its data is gone")
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "return once the server accepted the deletion")
	cmd.MarkFlagsMutuallyExclusive("wait", "no-wait")
	return cmd
}

func (a *App) followDeletion(parent context.Context, c *client.Client, op *client.DeletionOperation, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	last := op.Status
	for op.Status != "completed" && op.Status != "blocked" {
		var next *client.DeletionOperation
		err := sleepCtx(ctx, min(a.Poll, 250*time.Millisecond))
		if err == nil {
			next, err = c.DeletionOperation(ctx, op.ID)
		}
		if err != nil && ctx.Err() != nil && parent.Err() == nil {
			break // the server goes on without us
		}
		if err != nil {
			if client.IsStatus(err, 404) { // gone: finished and cleaned up
				op.Status = "completed"
				break
			}
			return err
		}
		op = next
		if op.Status != last {
			last = op.Status
			a.info("%s: %s\n", op.ID, op.Status)
		}
	}
	// Only a completed operation is "deleted" (bugs-r2-opus 4): a blocked
	// one needs its node's owner, and one still running is reported as such.
	switch op.Status {
	case "blocked":
		_ = a.result(map[string]any{"event": "deletion_blocked", "id": op.TargetID, "operation": op}, func() {
			a.printf("%s: blocked: %s\n", firstNonEmpty(op.TargetID, op.ID), op.LastError)
		})
		return &client.Error{Status: 409, Code: "deletion_blocked", Message: fmt.Sprintf("deletion %s is blocked: %s", op.ID, firstNonEmpty(op.LastError, "see crowdvm deletion status "+op.ID))}
	case "completed", "":
		return a.result(map[string]any{"event": "deleted", "id": op.TargetID, "operation": op}, func() {
			a.printf("%s: %s\n", firstNonEmpty(op.TargetID, op.ID), firstNonEmpty(op.Status, "deleted"))
		})
	}
	return a.result(map[string]any{"event": "deletion_pending", "id": op.TargetID, "operation": op}, func() {
		a.printf("%s: still %s; follow it with: crowdvm deletion status %s\n", firstNonEmpty(op.TargetID, op.ID), op.Status, op.ID)
	})
}

func (a *App) deletionCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "deletion", Short: "Read deletion operations"}
	cmd.AddCommand(&cobra.Command{
		Use:   "status OPERATION_ID",
		Short: "Show a deletion operation: pending, processing, blocked or completed",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			op, err := c.DeletionOperation(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return a.result(op, func() {
				a.printf("%s %s (%s %s", op.ID, op.Status, op.Kind, op.TargetID)
				if op.Stage != "" {
					a.printf(", %s", op.Stage)
				}
				a.printf(")\n")
			})
		},
	})
	return cmd
}
