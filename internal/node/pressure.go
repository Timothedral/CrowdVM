package node

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/bench"
	"github.com/crowdvm/crowdvm/internal/node/vm"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// Pressure: what each sandbox got from its node, to answer later why it was
// slow. Once a minute the node reads each VM's counters (kernel memory and
// one QMP command) and adds a line per sandbox to pressure.tsv. An empty
// column is not known.
//
// Waiting for a CPU is not all of it: on a node that lends hardware threads a
// vCPU may never wait and still run slower, because another one shares its
// core and all cores clock lower. No counter shows that, so the node times a
// small fixed piece of work (probeCore). It is written as measured: a share
// of the best would change its meaning whenever the node restarts.

const (
	pressureStep = 10 * time.Second // probeCore and host load (bench drops intervals over 30 s)
	pressureLine = 6                // steps per line
	pressureMax  = 16 << 20         // bytes of pressure.tsv; one older file is kept
)

const pressureHeader = "#time\tsandbox\tvcpu\tcpus_used\tcpu_wait_pct\tread_MBps\twrite_MBps\treads_ps\twrites_ps\tread_ms\twrite_ms\tprobe_us\tnode_mhz\tnode_cpu_pct\tnode_mem_avail_MiB\tnode_cpu_some\tnode_mem_some\tnode_io_some\tnode_io_full\tmem_MiB\n"

// vmCounters are a VM's counters at one time.
type vmCounters struct {
	at        time.Time
	pid, vcpu int
	mem       int64                 // bytes the VM holds on the host (0: not known)
	threads   map[string]threadTime // by thread id
	disk      *vm.DiskCounters      // nil: qemu did not answer
}

// threadTime is how long a thread ran, and was ready but had no CPU, in ns.
type threadTime struct{ run, wait uint64 }

// readCounters reads all running VMs at once.
func (n *Node) readCounters(ctx context.Context) map[string]vmCounters {
	meter, _ := n.drv.(vm.DiskMeter)
	pids, _ := n.drv.(vm.PIDer)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	out := map[string]vmCounters{}
	n.mu.Lock()
	for id, r := range n.vms {
		if !active(r.status.State) {
			continue
		}
		c := vmCounters{vcpu: r.spec.Size.VCPU}
		wg.Go(func() {
			if pids != nil {
				c.pid = pids.PID(id)
				c.threads = threadTimes(c.pid)
				c.mem = residentBytes(c.pid)
			}
			if meter != nil {
				if d, err := meter.DiskCounters(ctx, id); err == nil {
					c.disk = &d
				}
			}
			c.at = time.Now()
			mu.Lock()
			out[id] = c
			mu.Unlock()
		})
	}
	n.mu.Unlock()
	wg.Wait()
	return out
}

// pressureLines is what the VMs did between two readings.
func pressureLines(from, to map[string]vmCounters, host string) string {
	var b strings.Builder
	for id, c := range to {
		a, ok := from[id]
		if !ok || a.pid != c.pid {
			continue
		}
		s, cpu, disk := c.at.Sub(a.at).Seconds(), "\t", "\t\t\t\t\t"
		if len(a.threads) > 0 && len(c.threads) > 0 {
			// Thread by thread: qemu's disk threads come and go, and one
			// that ends takes its times along.
			var run, wait float64
			for id, y := range c.threads {
				if x := a.threads[id]; y.run >= x.run && y.wait >= x.wait {
					run, wait = run+float64(y.run-x.run), wait+float64(y.wait-x.wait)
				}
			}
			cpu = fmt.Sprintf("%.2f\t%.0f", run/1e9/s, 100*wait/max(run+wait, 1))
		}
		if x, y := a.disk, c.disk; x != nil && y != nil {
			rd, wr := float64(y.Reads-x.Reads), float64(y.Writes-x.Writes)
			disk = fmt.Sprintf("%.1f\t%.1f\t%.0f\t%.0f\t%.1f\t%.1f", float64(y.ReadBytes-x.ReadBytes)/1e6/s, float64(y.WriteBytes-x.WriteBytes)/1e6/s,
				rd/s, wr/s, float64(y.ReadNs-x.ReadNs)/1e6/max(rd, 1), float64(y.WriteNs-x.WriteNs)/1e6/max(wr, 1))
		}
		mem := ""
		if c.mem > 0 {
			mem = fmt.Sprint(c.mem >> 20)
		}
		fmt.Fprintf(&b, "%s\t%s\t%d\t%s\t%s\t%s\t%s\n", c.at.UTC().Format("2006-01-02T15:04Z"), id, c.vcpu, cpu, disk, host, mem)
	}
	return b.String()
}

// hostColumns are the node's own: the median probe, and means of the samples.
func hostColumns(probes []time.Duration, mhz []float64, load []*proto.HostLoad) string {
	mean := func(f func(*proto.HostLoad) *float64) string {
		var sum, n float64
		for _, l := range load {
			if v := f(l); v != nil {
				sum, n = sum+*v, n+1
			}
		}
		if n == 0 {
			return ""
		}
		return fmt.Sprintf("%.1f", sum/n)
	}
	var probe, clock string
	if n := len(probes); n > 0 {
		slices.Sort(probes)
		probe = fmt.Sprint(probes[n/2].Microseconds())
	}
	if n := len(mhz); n > 0 {
		var sum float64
		for _, v := range mhz {
			sum += v
		}
		clock = fmt.Sprintf("%.0f", sum/float64(n))
	}
	return strings.Join([]string{probe, clock,
		mean(func(l *proto.HostLoad) *float64 { v := l.CPUBusy * 100; return &v }),
		mean(func(l *proto.HostLoad) *float64 { v := float64(l.MemAvailMiB); return &v }),
		mean(func(l *proto.HostLoad) *float64 { return l.CPUPressure }),
		mean(func(l *proto.HostLoad) *float64 { return l.MemPressure }),
		mean(func(l *proto.HostLoad) *float64 { return l.IOPressure }),
		mean(func(l *proto.HostLoad) *float64 { return l.IOFullPressure })}, "\t")
}

func (n *Node) pressureLoop(ctx context.Context) {
	add, stop := pressureFile(filepath.Join(n.config().DataDir, "pressure.tsv"), pressureMax, n.log)
	defer stop()
	var sampler bench.LoadSampler
	var probes []time.Duration
	var mhz []float64
	var load []*proto.HostLoad
	var last map[string]vmCounters
	t := time.NewTicker(pressureStep)
	defer t.Stop()
	for i := 0; ; i++ {
		if d := probeCore(); d > 0 {
			probes = append(probes, d)
		}
		if m := cpuMHz(); m > 0 {
			mhz = append(mhz, m)
		}
		if l := sampler.Sample(); l != nil {
			load = append(load, l)
		}
		if i%pressureLine == 0 {
			now := n.readCounters(ctx)
			lines := pressureLines(last, now, hostColumns(probes, mhz, load))
			add(lines)
			n.reportPressure(lines)
			last, probes, mhz, load = now, probes[:0], mhz[:0], load[:0]
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// reportPressure keeps lines for the next heartbeat.
func (n *Node) reportPressure(lines string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.pressure)+len(lines) > 256<<10 { // the server was away for long
		n.pressure = ""
	}
	n.pressure += lines
}

func (n *Node) takePressure() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	s := n.pressure
	n.pressure = ""
	if s != "" {
		s = pressureHeader + s
	}
	return s
}

// pressureFile adds lines to the file from a goroutine of its own: a drive
// that stalls holds up neither the readings nor, for an hour, their lines.
// Over limit bytes the file becomes the older one, replacing that.
func pressureFile(path string, limit int64, log *slog.Logger) (add func(string), stop func()) {
	ch := make(chan string, 60)
	go func() {
		if otherColumns(path) {
			_ = os.Rename(path, path+".old")
		}
		for s := range ch {
			if err := appendPressure(path, s, limit); err != nil {
				log.Warn("pressure.tsv", "err", err)
			}
		}
	}()
	return func(s string) {
		if s != "" {
			select {
			case ch <- s:
			default:
			}
		}
	}, func() { close(ch) }
}

// otherColumns: the file was written by a version with other columns.
func otherColumns(path string) bool {
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	b := make([]byte, len(pressureHeader))
	_, _ = io.ReadFull(f, b)
	return string(b) != pressureHeader
}

func appendPressure(path, s string, limit int64) error {
	st, err := os.Stat(path)
	if err == nil && st.Size()+int64(len(s)) > limit {
		if err := os.Rename(path, path+".old"); err != nil {
			return err
		}
		st = nil
	}
	if st == nil || st.Size() == 0 {
		s = pressureHeader + s
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(s)
	return err
}

// coreWork is the fixed work: sorting numbers that fit the core's own cache,
// so that its time depends on the core and not on the memory.
func coreWork() {
	var a [8192]uint64
	x := uint64(88172645463325252)
	for i := range a {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		a[i] = x
	}
	slices.Sort(a[:])
}
