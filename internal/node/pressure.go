package node

import (
	"context"
	"fmt"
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

// Pressure: how much each sandbox is slowed down by its node. Once a minute
// the node reads each VM's counters (kernel memory and one QMP command), adds
// a line per sandbox to pressure.tsv and decides whether the node holds the
// sandbox back, and by what (VMStatus.Slow).
//
// Waiting for a CPU is not all of it: on a node that lends hardware threads a
// vCPU may never wait and still run slower, because another one shares its
// core and all cores clock lower. No counter shows that, so the node times a
// small fixed piece of work (probeCore).

const (
	pressureStep = 10 * time.Second // probeCore and host load (bench drops intervals over 30 s)
	pressureLine = 6                // steps per line
	pressureMax  = 16 << 20         // bytes of pressure.tsv; one older file is kept

	slowCPU    = 0.80 // a sandbox whose CPUs give less of their full speed is slow
	slowReadMs = 50
)

const pressureHeader = "#time\tsandbox\tvcpu\tcpus_used\tcpu_wait_pct\tread_MBps\twrite_MBps\treads_ps\twrites_ps\tread_ms\twrite_ms\tcore_speed_pct\tnode_cpu_pct\tnode_mem_avail_MiB\tnode_cpu_some\tnode_mem_some\tnode_io_some\tnode_io_full\n"

// vmCounters are a VM's counters at one time.
type vmCounters struct {
	at        time.Time
	pid, vcpu int
	run, wait uint64 // ns its threads ran, and were ready but had no CPU
	disk      vm.DiskCounters
}

// vmRates is what a VM did between two readings.
type vmRates struct {
	cpus, wait      float64 // CPUs used; share of the time it wanted one and had none
	readBps, wrBps  float64
	reads, writes   float64 // requests/s
	readMs, writeMs float64 // mean time of a request
}

func ratesBetween(a, b vmCounters) (r vmRates, ok bool) {
	s, x, y := b.at.Sub(a.at).Seconds(), a.disk, b.disk
	if a.pid != b.pid || s <= 0 || b.run < a.run || b.wait < a.wait {
		return r, false // another process
	}
	run, wait := float64(b.run-a.run), float64(b.wait-a.wait)
	r.cpus, r.wait = run/1e9/s, wait/max(run+wait, 1)
	if n, m := y.Reads-x.Reads, y.Writes-x.Writes; x.Reads > 0 && n >= 0 && m >= 0 { // else a reading failed
		r.reads, r.writes = float64(n)/s, float64(m)/s
		r.readBps, r.wrBps = float64(y.ReadBytes-x.ReadBytes)/s, float64(y.WriteBytes-x.WriteBytes)/s
		r.readMs, r.writeMs = float64(y.ReadNs-x.ReadNs)/1e6/float64(max(n, 1)), float64(y.WriteNs-x.WriteNs)/1e6/float64(max(m, 1))
	}
	return r, true
}

// slowReason says why a sandbox is slower than its size promises, "" if the
// node does not hold it back. speed is that of a core now, of a free one's.
func slowReason(r vmRates, vcpu int, speed float64) string {
	var why []string
	if got := speed * (1 - r.wait); got < slowCPU && r.cpus >= 0.1*float64(vcpu) {
		why = append(why, fmt.Sprintf("its CPUs run at %.0f%% of their full speed (the node's cores are shared and busy)", got*100))
	}
	if r.reads >= 1 && r.readMs >= slowReadMs {
		why = append(why, fmt.Sprintf("a disk read takes %.0f ms (the node's drive or disk budget cannot keep up)", r.readMs))
	}
	return strings.Join(why, "; ")
}

// coreSpeed is the speed of a core over the last minute as a share of the
// best this node has seen since it started.
type coreSpeed struct {
	probes []time.Duration
	best   time.Duration
}

func (c *coreSpeed) add(d time.Duration) {
	if d > 0 {
		c.probes = append(c.probes, d)
		if c.best == 0 || d < c.best {
			c.best = d
		}
	}
}

func (c *coreSpeed) take() float64 {
	n := len(c.probes)
	if n == 0 {
		return 1 // not known on this OS
	}
	slices.Sort(c.probes)
	d := c.probes[n/2]
	c.probes = c.probes[:0]
	return float64(c.best) / float64(d)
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

type slowReasons struct {
	mu sync.Mutex
	by map[string]string // by sandbox, over the last minute
}

// withSlow adds why each sandbox is slow to the statuses of a heartbeat.
func (n *Node) withSlow(vms []proto.VMStatus) []proto.VMStatus {
	n.slow.mu.Lock()
	defer n.slow.mu.Unlock()
	for i := range vms {
		vms[i].Slow = n.slow.by[vms[i].SandboxID]
	}
	return vms
}

// readCounters reads all running VMs at once: one whose qemu hangs on a
// stalled disk does not hold up the others.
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
				c.run, c.wait = schedTimes(c.pid)
			}
			if meter != nil {
				c.disk, _ = meter.DiskCounters(ctx, id)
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

func (n *Node) pressureLoop(ctx context.Context) {
	var core coreSpeed
	var load bench.LoadSampler
	var host *proto.HostLoad
	var last map[string]vmCounters
	t := time.NewTicker(pressureStep)
	defer t.Stop()
	for i := 0; ; i++ {
		core.add(probeCore())
		if l := load.Sample(); l != nil {
			host = l
		}
		if i%pressureLine == 0 {
			now, speed := n.readCounters(ctx), core.take()
			lines, slow := pressureLines(last, now, speed, host)
			n.slow.mu.Lock()
			n.slow.by = slow
			n.slow.mu.Unlock()
			if err := appendPressure(filepath.Join(n.config().DataDir, "pressure.tsv"), lines, pressureMax); err != nil {
				n.log.Warn("pressure.tsv", "err", err)
			}
			last = now
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// pressureLines is the last minute: the lines for the file, and why which
// sandbox is slow.
func pressureLines(from, to map[string]vmCounters, speed float64, l *proto.HostLoad) (string, map[string]string) {
	if l == nil {
		l = &proto.HostLoad{}
	}
	num := func(v *float64) string {
		if v == nil {
			return "" // not known on this OS
		}
		return fmt.Sprintf("%.1f", *v)
	}
	host := fmt.Sprintf("%.0f\t%.0f\t%d\t%s\t%s\t%s\t%s", speed*100, l.CPUBusy*100, l.MemAvailMiB, num(l.CPUPressure), num(l.MemPressure), num(l.IOPressure), num(l.IOFullPressure))
	if l.CPUBusy < 0.5 {
		speed = 1 // an idle CPU clocks down: that slows nobody
	}
	var b strings.Builder
	slow := map[string]string{}
	for id, c := range to {
		a, ok := from[id]
		if !ok {
			continue
		}
		r, ok := ratesBetween(a, c)
		if !ok {
			continue
		}
		if why := slowReason(r, c.vcpu, speed); why != "" {
			slow[id] = why
		}
		fmt.Fprintf(&b, "%s\t%s\t%d\t%.2f\t%.0f\t%.1f\t%.1f\t%.0f\t%.0f\t%.1f\t%.1f\t%s\n", c.at.UTC().Format("2006-01-02T15:04Z"), id, c.vcpu,
			r.cpus, r.wait*100, r.readBps/1e6, r.wrBps/1e6, r.reads, r.writes, r.readMs, r.writeMs, host)
	}
	return b.String(), slow
}

// appendPressure adds s to the file. Over limit bytes the file becomes the
// older one, replacing that.
func appendPressure(path, s string, limit int64) error {
	if s == "" {
		return nil
	}
	st, err := os.Stat(path)
	if err == nil && st.Size()+int64(len(s)) > limit {
		if err = os.Rename(path, path+".old"); err != nil {
			return err
		}
		err = os.ErrNotExist
	}
	if err != nil {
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
