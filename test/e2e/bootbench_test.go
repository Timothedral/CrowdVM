package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestBootBench times `crowdvm new` from the start of the command to the end
// (the sandbox answers a command), one VM at a time. Each version to compare
// gets a server and a node of its own, and their boots alternate, so a busy
// machine slows all of them alike. Run it through scripts/bootbench.sh, which
// can also put a delay on the links to the servers.
//
//	CROWDVM_E2E=1 CROWDVM_BOOTBENCH=5   boots per version and disk speed
//	CROWDVM_BOOTBENCH_MBPS=0,20,4       disk speeds in MB/s (0 = no limit)
//	CROWDVM_BOOTBENCH_BIN=DIR,DIR       binaries of the versions (make build's bin/; default: this checkout)
//	CROWDVM_BOOTBENCH_CMD=CMD           run CMD in each sandbox and print its output
func TestBootBench(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("CROWDVM_BOOTBENCH"))
	if os.Getenv("CROWDVM_E2E") != "1" || n <= 0 {
		t.Skip("set CROWDVM_E2E=1 CROWDVM_BOOTBENCH=N")
	}
	killStale(t, runsRoot())
	watchdog(t)
	var vs []*benchVersion
	for i, dir := range strings.Split(os.Getenv("CROWDVM_BOOTBENCH_BIN"), ",") {
		vs = append(vs, &benchVersion{name: or(filepath.Base(dir), "checkout"), c: newBenchCluster(t, i, dir)})
	}
	for _, mbps := range strings.Split(or(os.Getenv("CROWDVM_BOOTBENCH_MBPS"), "0"), ",") {
		for _, v := range vs {
			v.total, v.healthy, v.rest, v.layer, v.stages = nil, nil, nil, nil, map[string][]float64{}
			v.c.runBenchNode(t, mbps)
		}
		for i := range n {
			for _, v := range vs {
				v.boot(t, mbps, i)
			}
		}
		for _, v := range vs {
			t.Logf("RESULT %s, disk %s MB/s, %d of %d boots: new median %.2fs (%.2f-%.2f), launch to healthy %.2fs, rest %.2fs, disk written %.0f MiB",
				v.name, mbps, len(v.total), n, median(v.total), least(v.total), most(v.total), median(v.healthy), median(v.rest), median(v.layer))
			var names []string
			for s := range v.stages {
				names = append(names, s)
			}
			sort.Slice(names, func(i, j int) bool { return median(v.stages[names[i]]) < median(v.stages[names[j]]) })
			var b strings.Builder
			for _, s := range names {
				fmt.Fprintf(&b, " %s %.2f", s, median(v.stages[s]))
			}
			if b.Len() > 0 {
				t.Logf("STAGES %s, disk %s MB/s (median, seconds since the kernel started):%s", v.name, mbps, b.String())
			}
		}
	}
}

type benchVersion struct {
	name                        string
	c                           *cluster
	total, healthy, rest, layer []float64
	stages                      map[string][]float64
}

var stageRe = regexp.MustCompile(`([a-z-]+) ([0-9.]+)s`)

func (v *benchVersion) boot(t *testing.T, mbps string, i int) {
	node := v.c.nodes[0]
	t0 := time.Now()
	r := v.c.cliT(t, 6*time.Minute, "new", "--json", "--type", "4c4g", "--name", fmt.Sprintf("bb-%s-%d", mbps, i), "--node", node.name, "--ttl", "3600")
	id := gets(r.event("created"), "id")
	if id != "" {
		defer v.c.deleteSandbox(t, id)
	}
	if r.code != 0 {
		b, _ := os.ReadFile(filepath.Join(node.dir, "vm", "vms", id, "console.log"))
		t.Logf("%s, disk %s MB/s, boot %d FAILED after %s: %v\nconsole: %s", v.name, mbps, i, time.Since(t0).Round(time.Second), r, tail(string(b), 1500))
		return
	}
	line := v.c.healthyLine(node, id)
	d, h, mib := r.dur.Seconds(), seconds(line), overlayMiB(node, id) // mib: what the first periodic snapshot uploads
	v.total, v.healthy, v.rest, v.layer = append(v.total, d), append(v.healthy, h), append(v.rest, d-h), append(v.layer, mib)
	stages := after(line, "(since the kernel started):")
	for _, m := range stageRe.FindAllStringSubmatch(stages, -1) {
		x, _ := strconv.ParseFloat(m[2], 64)
		v.stages[m[1]] = append(v.stages[m[1]], x)
	}
	t.Logf("%s, disk %s MB/s, boot %d: new %.2fs, launch to healthy %.2fs, disk written %.0f MiB | %s", v.name, mbps, i, d, h, mib, stages)
	if cmd := os.Getenv("CROWDVM_BOOTBENCH_CMD"); cmd != "" {
		t.Logf("%s", v.c.cliT(t, 2*time.Minute, "exec", id, "--json=false", "--timeout", "100", "--", cmd).out)
	}
}

// newBenchCluster is a server and one node with the base image imported
// from a reflink, without the push to the server and the second node.
func newBenchCluster(t *testing.T, i int, bin string) *cluster {
	c := newCluster(t, i+1)
	if p, _ := strconv.Atoi(os.Getenv("CROWDVM_BOOTBENCH_PORT")); p > 0 {
		c.port = p + i // scripts/bootbench.sh delays these ports
	}
	t.Cleanup(func() { c.teardown(t, t.Failed()) })
	for _, d := range []string{c.bin, c.logs, c.home} {
		must(t, os.MkdirAll(d, 0o755))
	}
	c.benchBinaries(t, bin)
	c.hooks = startReceivers(t)
	c.startServer(t)
	c.login(t)
	c.joinNode(t, 1)
	c.nodeCmd(t, c.nodes[0], 5*time.Minute, "image", "import", baseImage())
	// 4 CPUs: a 4-vCPU sandbox gets the whole disk budget (disk-mbps).
	c.nodeCmd(t, c.nodes[0], 30*time.Second, "config", "set", "cpus", "4")
	c.nodeCmd(t, c.nodes[0], 30*time.Second, "config", "set", "snapshot-interval", "0")
	return c
}

// benchBinaries puts the binaries of dir ("" = this checkout) in place.
func (c *cluster) benchBinaries(t *testing.T, dir string) {
	if dir == "" {
		c.build(t)
		return
	}
	for _, b := range []string{"crowdvm", "crowdvm-server", "crowdvm-node", "crowdvm-guest"} {
		c.cmd(t, time.Minute, nil, "cp", "-f", "--remove-destination", filepath.Join(dir, b), filepath.Join(c.bin, b))
	}
}

// runBenchNode (re)starts the node with a disk budget of mbps and waits
// until the server sees it.
func (c *cluster) runBenchNode(t *testing.T, mbps string) {
	n := c.nodes[0]
	if n.proc != nil {
		c.stopProc(n.proc)
	}
	c.nodeCmd(t, n, 30*time.Second, "config", "set", "disk-mbps", mbps)
	n.proc = c.start(t, n.name, c.nodeBin(), "run", "--data-dir", n.dir)
	time.Sleep(2 * time.Second) // the server notices the old connection's end
	waitFor(t, 60*time.Second, 200*time.Millisecond, "node online", func() (bool, string) {
		var out struct {
			Nodes []struct {
				Online bool     `json:"online"`
				Images []string `json:"images"`
			} `json:"nodes"`
		}
		c.apiJSON(t, "GET", "/nodes", nil, &out)
		return len(out.Nodes) == 1 && out.Nodes[0].Online && contains(out.Nodes[0].Images, c.image), fmt.Sprintf("%+v", out.Nodes)
	})
}

func (c *cluster) stopProc(p *proc) {
	_ = p.cmd.Process.Signal(os.Interrupt)
	select {
	case <-p.done:
	case <-time.After(20 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// healthyLine is the node log's last "guest healthy" line for sandbox id.
func (c *cluster) healthyLine(n *node, id string) string {
	b, _ := os.ReadFile(filepath.Join(c.logs, n.name+".log"))
	last := ""
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, id) && strings.Contains(l, "guest healthy") {
			last = strings.TrimSuffix(strings.TrimSpace(l), `"`)
		}
	}
	return last
}

// overlayMiB is the size of sandbox id's disk above the base image.
func overlayMiB(n *node, id string) float64 {
	files, _ := filepath.Glob(filepath.Join(n.dir, "vm", "disks", id+"-*.qcow2"))
	var size float64
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil {
			size += float64(fi.Size()) / (1 << 20)
		}
	}
	return size
}

func after(s, sep string) string { _, a, _ := strings.Cut(s, sep); return strings.TrimSpace(a) }

func seconds(line string) float64 {
	_, a, _ := strings.Cut(line, "guest healthy ")
	d, _ := time.ParseDuration(strings.SplitN(a, " ", 2)[0])
	return d.Seconds()
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func sorted(v []float64) []float64 { s := append([]float64(nil), v...); sort.Float64s(s); return s }

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := sorted(v)
	return (s[(len(s)-1)/2] + s[len(s)/2]) / 2
}

func least(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	return sorted(v)[0]
}

func most(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	return sorted(v)[len(v)-1]
}
