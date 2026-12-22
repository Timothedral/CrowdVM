package node

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/vm"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// A 4-vCPU sandbox over one minute, with made-up counters.
func TestPressureLines(t *testing.T) {
	t0 := time.Now()
	const s = uint64(time.Second)
	disk := func(reads int64, ms float64) vm.DiskCounters {
		return vm.DiskCounters{Reads: 1000 + reads, ReadNs: int64(float64(reads) * ms * 1e6), Writes: 6000, WriteBytes: 600e6}
	}
	for _, c := range []struct {
		name      string
		run, wait uint64
		disk      vm.DiskCounters
		speed     float64
		busy      float64
		want      []string // parts of the reason; none: not slow
	}{
		{"all is well", 240 * s, 6 * s, disk(6000, 2), 0.95, 0.9, nil},
		{"waits for a core", 120 * s, 120 * s, disk(0, 0), 1, 0.9, []string{"CPUs run at 50%"}},
		{"never waits, but cores are shared", 240 * s, 0, disk(0, 0), 0.65, 0.8, []string{"CPUs run at 65%"}},
		{"both", 120 * s, 120 * s, disk(0, 0), 0.6, 0.8, []string{"CPUs run at 30%"}},
		{"slow clock of an idle host", 240 * s, 0, disk(0, 0), 0.4, 0.1, nil},
		{"idle sandbox on a busy host", 3 * s, 3 * s, disk(0, 0), 0.6, 0.9, nil},
		{"slow drive", 60 * s, 0, disk(600, 180), 1, 0.3, []string{"disk read takes 180 ms"}},
		{"a single slow read", 60 * s, 0, disk(1, 900), 1, 0.3, nil},
		{"CPU and drive", 240 * s, 0, disk(600, 180), 0.5, 0.9, []string{"CPUs run at 50%", "; a disk read takes 180 ms"}},
		{"disk counters missing", 60 * s, 0, vm.DiskCounters{}, 1, 0.9, nil},
	} {
		from := map[string]vmCounters{"bx": {at: t0, pid: 7, vcpu: 4, run: s, wait: s, disk: vm.DiskCounters{Reads: 1000}}}
		to := map[string]vmCounters{
			"bx":  {at: t0.Add(time.Minute), pid: 7, vcpu: 4, run: s + c.run, wait: s + c.wait, disk: c.disk},
			"new": {at: t0, pid: 9, vcpu: 1},
		}
		lines, slow := pressureLines(from, to, c.speed, &proto.HostLoad{CPUBusy: c.busy})
		if len(slow) != min(len(c.want), 1) {
			t.Errorf("%s: slow is %v", c.name, slow)
		}
		for _, w := range c.want {
			if !strings.Contains(slow["bx"], w) {
				t.Errorf("%s: %q lacks %q", c.name, slow["bx"], w)
			}
		}
		if n, m := strings.Count(lines, "\t"), strings.Count(pressureHeader, "\t"); n != m || strings.Count(lines, "\n") != 1 {
			t.Errorf("%s: %d tabs, the header has %d: %q", c.name, n, m, lines)
		}
	}
	if lines, slow := pressureLines(map[string]vmCounters{"bx": {at: t0, pid: 7}}, map[string]vmCounters{"bx": {at: t0.Add(time.Minute), pid: 8}}, 1, nil); lines != "" || len(slow) > 0 {
		t.Errorf("counters of another process compared: %q %v", lines, slow)
	}
}

func TestCoreSpeed(t *testing.T) {
	var c coreSpeed
	if s := c.take(); s != 1 {
		t.Errorf("unknown speed is %v", s)
	}
	for _, d := range []time.Duration{4, 4, 5, 0} {
		c.add(d)
	}
	if s := c.take(); s != 1 {
		t.Errorf("a free core: %v", s)
	}
	for _, d := range []time.Duration{8, 4, 8} {
		c.add(d)
	}
	if s := c.take(); s != 0.5 {
		t.Errorf("half speed: %v", s)
	}
}

func TestAppendPressure(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pressure.tsv")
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
