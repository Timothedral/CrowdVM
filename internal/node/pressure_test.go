package node

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/vm"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// columns are the fields of one line by their name in the header.
func columns(t *testing.T, line string) map[string]string {
	t.Helper()
	k, v := strings.Split(strings.TrimSpace(pressureHeader), "\t"), strings.Split(strings.TrimSuffix(line, "\n"), "\t")
	if len(k) != len(v) {
		t.Fatalf("%d columns, the header has %d: %q", len(v), len(k), line)
	}
	out := map[string]string{}
	for i := range k {
		out[k[i]] = v[i]
	}
	return out
}

// A 4-vCPU sandbox over one minute, with made-up counters.
func TestPressureLines(t *testing.T) {
	const s = uint64(time.Second)
	t0 := time.Now()
	threads := map[string]threadTime{"vcpu": {100 * s, 10 * s}, "worker": {5 * s, 50 * s}}
	from := vmCounters{at: t0, pid: 7, vcpu: 4, threads: threads, disk: &vm.DiskCounters{Reads: 1000, Writes: 10}}
	to := from
	to.at = t0.Add(time.Minute)
	line := func() map[string]string {
		return columns(t, pressureLines(map[string]vmCounters{"bx": from}, map[string]vmCounters{"bx": to, "new": {pid: 9}}, hostColumns(nil, nil, nil)))
	}
	expect := func(c map[string]string, want map[string]string) {
		t.Helper()
		for k, v := range want {
			if c[k] != v {
				t.Errorf("%s is %q, want %q", k, c[k], v)
			}
		}
	}

	to.mem = 3 << 30
	expect(line(), map[string]string{"mem_MiB": "3072"})

	// The worker ended and took 50 s of waiting along, another one began.
	to.threads = map[string]threadTime{"vcpu": {145 * s, 20 * s}, "worker2": {3 * s, 2 * s}}
	to.disk = &vm.DiskCounters{Reads: 1600, ReadBytes: 600e6, ReadNs: 600 * 180e6, Writes: 70, WriteBytes: 60e6, WriteNs: 60 * 5514e6}
	expect(line(), map[string]string{"sandbox": "bx", "vcpu": "4", "cpus_used": "0.80", "cpu_wait_pct": "20", "read_MBps": "10.0",
		"write_MBps": "1.0", "reads_ps": "10", "writes_ps": "1", "read_ms": "180.0", "write_ms": "5514.0", "node_cpu_pct": ""})

	// QEMU did not answer: not known, which is not the same as 0.
	good := to.disk
	noDisk := map[string]string{"cpus_used": "0.80", "read_MBps": "", "write_MBps": "", "reads_ps": "", "writes_ps": "", "read_ms": "", "write_ms": ""}
	to.disk = nil
	expect(line(), noDisk)
	to.disk, from.disk = good, nil
	expect(line(), noDisk)

	// No thread times (not Linux).
	to.threads = nil
	expect(line(), map[string]string{"cpus_used": "", "cpu_wait_pct": ""})

	to.pid = 8
	if l := pressureLines(map[string]vmCounters{"bx": from}, map[string]vmCounters{"bx": to}, ""); l != "" {
		t.Errorf("counters of another process compared: %q", l)
	}
}

func TestHostColumns(t *testing.T) {
	line := strings.Repeat("\t", 11)
	f := func(v float64) *float64 { return &v }
	c := columns(t, line+hostColumns([]time.Duration{900 * time.Microsecond, 610 * time.Microsecond, 620 * time.Microsecond}, []float64{2400, 2700.4},
		[]*proto.HostLoad{{CPUBusy: 0.2, MemAvailMiB: 100, IOPressure: f(10)}, {CPUBusy: 0.8, MemAvailMiB: 300, IOPressure: f(30)}})+"\t")
	want := map[string]string{"probe_us": "620", "node_mhz": "2550", "node_cpu_pct": "50.0", "node_mem_avail_MiB": "200.0", "node_io_some": "20.0", "node_io_full": ""}
	for k, v := range want {
		if c[k] != v {
			t.Errorf("%s is %q, want %q", k, c[k], v)
		}
	}
	// After a restart under load the only probes are slow ones: the value
	// stays what was measured.
	if c := columns(t, line+hostColumns([]time.Duration{900 * time.Microsecond}, nil, nil)+"\t"); c["probe_us"] != "900" || c["node_mhz"] != "" || c["node_cpu_pct"] != "" {
		t.Errorf("one slow probe, nothing else known: %v", c)
	}
}

func TestAppendPressure(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pressure.tsv")
	os.WriteFile(p, nil, 0o600) // left by a full disk
	limit := int64(len(pressureHeader)) + 250
	for range 9 {
		if err := appendPressure(p, strings.Repeat("x", 99)+"\n", limit); err != nil {
			t.Fatal(err)
		}
	}
	for f, lines := range map[string]int{p: 1, p + ".old": 2} {
		b, _ := os.ReadFile(f)
		if int64(len(b)) > limit || !strings.HasPrefix(string(b), "#time") || strings.Count(string(b), "xxx\n") != lines {
			t.Errorf("%s: %d bytes, %d lines", f, len(b), strings.Count(string(b), "xxx\n"))
		}
	}
}

// A file from before an update keeps its own header, as the older file.
func TestPressureNewColumns(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pressure.tsv")
	os.WriteFile(p, []byte("#time\tsandbox\nold line\n"), 0o600)
	add, stop := pressureFile(p, 1<<20, slog.New(slog.DiscardHandler))
	add("new line\n")
	stop()
	for f, want := range map[string]string{p: pressureHeader + "new line\n", p + ".old": "#time\tsandbox\nold line\n"} {
		var b []byte
		for t0 := time.Now(); string(b) != want && time.Since(t0) < 5*time.Second; time.Sleep(5 * time.Millisecond) {
			b, _ = os.ReadFile(f)
		}
		if string(b) != want {
			t.Errorf("%s: %q", f, b)
		}
	}
	if otherColumns(p) {
		t.Error("the new file would be moved away at the next start")
	}
}

// The server gets each line once, and no pile of them after a long outage.
func TestTakePressure(t *testing.T) {
	n := &Node{}
	if s := n.takePressure(); s != "" {
		t.Errorf("nothing to report: %q", s)
	}
	n.reportPressure("a\n")
	n.reportPressure("b\n")
	if s := n.takePressure(); s != pressureHeader+"a\nb\n" || n.takePressure() != "" {
		t.Errorf("%q", s)
	}
	for range 40 {
		n.reportPressure(strings.Repeat("x", 9999) + "\n")
	}
	if s := n.takePressure(); len(s) > 300<<10 || len(s) < 10000 {
		t.Errorf("%d bytes after an outage", len(s))
	}
}

// BenchmarkProbeCore: ns/op over pressureStep is the share of a core it takes.
func BenchmarkProbeCore(b *testing.B) {
	if runtime.GOOS != "linux" {
		b.Skip("Linux only")
	}
	for b.Loop() {
		if d := probeCore(); d <= 0 || d > 100*time.Millisecond {
			b.Fatal(d)
		}
	}
}
