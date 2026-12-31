package server

// Load-aware placement. Reservations (the sizes of the sandboxes placed on a
// node) stay the hard limit for RAM and disk: a sandbox never goes where its
// size does not fit what the owner shares. Within that, the scheduler goes by what the
// host really does, because a node is someone's machine and its owner's own
// programs use it too:
//
//   - load = max(reserved share, live share) per resource, so neither idle
//     bookings nor a busy owner hide the other;
//   - score = free share of the bottleneck resource (CPU or memory) after
//     the new sandbox, plus the mean free share as a tie-breaker;
//   - a host short of memory takes nothing new (hard skip);
//   - a node with no vCPUs left to book takes a sandbox while enough of its CPU
//     is idle, for sharedPenalty points (sched_shared.go);
//   - a hot host (CPU busy, tasks stalling on CPU or memory, or all tasks
//     stalling on I/O) loses hotPenalty points: it is used only when no
//     cool node fits, unless it holds the sandbox's newest snapshot (a
//     local resume beats moving the disk through the server);
//   - a node where boots keep timing out loses backoffPenalty on top of
//     hotPenalty for a while (bootBackoff), whatever its load says; where it
//     holds the newest snapshot, only hotPenalty;
//   - host CPU and I/O stalls are smoothed: they rise fast and fall slowly,
//     so a busy host is avoided at once and trusted again only once it
//     stays quiet;
//   - a node that reports no load (older crowdvm-node) is placed by its
//     reservations alone, which can favor it while a pool is half updated.
//
// Everything is in memory from the heartbeats: placement costs the server a
// few comparisons per node, no extra queries.

import (
	"fmt"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/proto"
)

const (
	loadRise       = 0.6              // smoothing weight of a higher CPU reading
	loadFall       = 0.2              // ... of a lower one
	loadStale      = 50 * time.Second // older load is ignored (past the 45 s node timeout)
	hotCPU         = 0.90             // smoothed host CPU busy share: hot
	hotCPUPressure = 25.0             // PSI cpu "some avg10" %: hot, from this busy share on:
	hotCPUWaiting  = 0.6              // with idle threads left it is one program's own limit or a short burst
	hotMemPressure = 10.0             // PSI memory "some avg10" %: hot
	hotIOFull      = 5.0              // smoothed PSI io "full avg10" %: hot (sandboxes stall, boots time out)
	memFloorMiB    = 512              // host memory kept free beyond a quarter of the new sandbox's
	hotPenalty     = 600              // more than any load score (150), less than snapshot locality (1000)
	backoffPenalty = 300              // on top of hotPenalty: more than load, benchmark and image scores together (250)

	// Boot timeouts of two sandboxes in a row within the window back a node
	// off. The window is longer than the backoff, so one more failure after
	// it backs off again.
	bootTimeoutWindow = 2 * time.Hour
	bootBackoff       = time.Hour

	heartbeatWriteEvery = time.Minute // nodes row refresh without changes
)

// nodeLoad is a node's live host load (guarded by NodeConn.mu).
type nodeLoad struct {
	cpu    float64 // smoothed CPUBusy
	ioFull float64 // smoothed IOFullPressure, -1 unknown
	last   proto.HostLoad
	at     time.Time // zero: never reported
}

func (l *nodeLoad) observe(h *proto.HostLoad, now time.Time) {
	if h == nil {
		return
	}
	restart := l.at.IsZero() || now.Sub(l.at) > loadStale
	if restart {
		l.cpu = h.CPUBusy
	} else {
		l.cpu = smooth(l.cpu, h.CPUBusy)
	}
	switch {
	case h.IOFullPressure == nil:
		l.ioFull = -1
	case restart || l.ioFull < 0:
		l.ioFull = *h.IOFullPressure
	default:
		l.ioFull = smooth(l.ioFull, *h.IOFullPressure)
	}
	l.last, l.at = *h, now
}

func smooth(old, v float64) float64 {
	if v > old {
		return old + loadRise*(v-old)
	}
	return old + loadFall*(v-old)
}

// liveLoad is a fresh load reading for one placement.
type liveLoad struct {
	CPU                      float64 // smoothed busy share 0..1
	CPUNow                   float64 // the latest reading
	CPUAll                   float64 // ... with what spare sandboxes use
	MemTotalMiB, MemAvailMiB int
	CPUPressure, MemPressure float64 // PSI avg10 %, -1 unknown
	IOPressure, IOFull       float64 // PSI io "some avg10" %, smoothed "full avg10" %; -1 unknown
}

func (l liveLoad) hot() bool {
	return l.CPU >= hotCPU || l.CPUPressure >= hotCPUPressure && l.CPU >= hotCPUWaiting || l.MemPressure >= hotMemPressure || l.IOFull >= hotIOFull
}

// lowMemory: the host has too little memory left for sz.
func (l *liveLoad) lowMemory(sz api.SizeSpec) bool {
	return l != nil && l.MemTotalMiB > 0 && l.MemAvailMiB > 0 && l.MemAvailMiB < sz.MemoryMiB/4+memFloorMiB // 0: not measured (no MemAvailable)
}

// liveLoad returns the node's load, nil when it reports none or it is stale.
func (c *NodeConn) liveLoad(now time.Time) *liveLoad {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.load.at.IsZero() || now.Sub(c.load.at) > loadStale {
		return nil
	}
	h := c.load.last
	ll := &liveLoad{CPU: c.load.cpu, CPUNow: h.CPUBusy, CPUAll: h.CPUBusy + h.CPUSpare, MemTotalMiB: h.MemTotalMiB, MemAvailMiB: h.MemAvailMiB, CPUPressure: -1, MemPressure: -1, IOPressure: -1, IOFull: c.load.ioFull}
	if h.CPUPressure != nil {
		ll.CPUPressure = *h.CPUPressure
	}
	if h.MemPressure != nil {
		ll.MemPressure = *h.MemPressure
	}
	if h.IOPressure != nil {
		ll.IOPressure = *h.IOPressure
	}
	return ll
}

// bootRecord is a node's boot timeouts. The Server keeps it, not the
// NodeConn: a node with a stalled disk also drops its session now and then,
// and that must not clear the record.
type bootRecord struct {
	last   time.Time // latest boot timeout
	lastSb string    // the sandbox that timed out then
	until  time.Time // backed off until then
}

// bootTimedOut records that a sandbox's boot timed out on a node and reports
// whether the node is backed off. The same sandbox timing out again does not
// count against the node: its own disk may be what no longer boots.
func (s *Server) bootTimedOut(nodeID, sbID string, now time.Time) bool {
	s.earnMu.Lock()
	defer s.earnMu.Unlock()
	if s.bootRecords == nil {
		s.bootRecords = map[string]bootRecord{}
	}
	r := s.bootRecords[nodeID]
	if sbID != r.lastSb && now.Sub(r.last) < bootTimeoutWindow {
		r.until = now.Add(bootBackoff)
	}
	r.last, r.lastSb = now, sbID
	s.bootRecords[nodeID] = r
	return now.Before(r.until)
}

// backedOff: boots kept timing out on node id lately (a disk too slow to
// format a new sandbox's data partition in time shows no CPU or memory
// load), so new sandboxes go elsewhere first.
func (s *Server) backedOff(nodeID string, now time.Time) bool {
	s.earnMu.Lock()
	defer s.earnMu.Unlock()
	return now.Before(s.bootRecords[nodeID].until)
}

// loadJSON is the node's live load for the API (nil when unknown).
func (c *NodeConn) loadJSON() map[string]any {
	ll := c.liveLoad(time.Now())
	if ll == nil {
		return nil
	}
	m := map[string]any{"cpuBusy": round2(ll.CPU), "memTotalMiB": ll.MemTotalMiB, "memAvailMiB": ll.MemAvailMiB, "hot": ll.hot(),
		"cpuPressure": nil, "memPressure": nil, "ioPressure": nil, "ioFullPressure": nil}
	if ll.CPUPressure >= 0 {
		m["cpuPressure"] = ll.CPUPressure
	}
	if ll.MemPressure >= 0 {
		m["memPressure"] = ll.MemPressure
	}
	if ll.IOPressure >= 0 {
		m["ioPressure"] = ll.IOPressure
	}
	if ll.IOFull >= 0 {
		m["ioFullPressure"] = round2(ll.IOFull)
	}
	return m
}

func round2(f float64) float64 { return float64(int(f*100+0.5)) / 100 }

// assess decides whether a node with shared capacity c, reservations used
// and live load ll (nil: unknown) can take a sandbox of size sz. It returns
// why not, or the node's load score (0..150, higher = more room) and
// whether the host is hot (the caller subtracts hotPenalty).
func assess(c proto.Capacity, used proto.Usage, sz api.SizeSpec, ll *liveLoad) (score float64, hot bool, why string) {
	switch {
	case c.VCPU <= 0 || c.MemoryMiB <= 0:
		return 0, false, "shares nothing"
	case used.VCPU+sz.VCPU > c.VCPU:
		return 0, false, fmt.Sprintf("%d of %d vCPUs free, %d needed", max(0, c.VCPU-used.VCPU), c.VCPU, sz.VCPU)
	case used.MemoryMiB+sz.MemoryMiB > c.MemoryMiB:
		return 0, false, fmt.Sprintf("%d of %d GB RAM free, %d needed", max(0, c.MemoryMiB-used.MemoryMiB)/1024, c.MemoryMiB/1024, sz.MemoryMiB/1024)
	case used.DiskGiB+sz.DiskGiB > c.DiskGiB:
		return 0, false, "not enough free disk"
	case c.MaxSandboxes > 0 && used.VMs+1 > c.MaxSandboxes:
		return 0, false, fmt.Sprintf("runs its maximum of %d sandboxes", c.MaxSandboxes)
	}
	cpu := float64(used.VCPU+sz.VCPU) / float64(c.VCPU)
	mem := float64(used.MemoryMiB+sz.MemoryMiB) / float64(c.MemoryMiB)
	if ll != nil {
		if ll.lowMemory(sz) {
			return 0, false, "host low on memory"
		}
		if ll.MemTotalMiB > 0 && ll.MemAvailMiB > 0 {
			mem = max(mem, 1-float64(ll.MemAvailMiB-sz.MemoryMiB)/float64(ll.MemTotalMiB))
		}
		cpu = max(cpu, ll.CPU)
		hot = ll.hot()
	}
	cpu, mem = min(max(cpu, 0), 1), min(max(mem, 0), 1)
	return 100*(1-max(cpu, mem)) + 50*(1-(cpu+mem)/2), hot, ""
}

// fitsNow counts per size how many more sandboxes of that size the pool
// could place right now: each usable node is filled with that size by the
// same checks pickNode runs (reservations, then a host short of memory) for
// a request without placement rules. An estimate for agents deciding how
// much work to send out: other users start sandboxes too. So a hot node
// counts for nothing, though a sandbox that fits nowhere else still starts
// there: extra work would be slow on it, and slow its owner down.
// spare counts the same for spare sandboxes.
func (s *Server) fitsNow() (out, spare map[string]int) {
	out, spare = map[string]int{}, map[string]int{}
	for _, sz := range api.Sizes {
		out[sz.Name], spare[sz.Name] = 0, 0
	}
	nodes, err := s.Nodes()
	if err != nil {
		return out, spare
	}
	online := s.nodes.online()
	reserved := s.reservations("")
	haveCurrent := s.currentNodeOnline()
	now := time.Now()
	for _, n := range nodes {
		conn := online[n.ID]
		if conn == nil || n.Disabled || n.Info.Paused || (haveCurrent && nodeOutdated(n)) {
			continue
		}
		base, ll := reserved[n.ID], conn.liveLoad(now)
		if n.Info.Spare {
			for _, sz := range api.Sizes {
				spare[sz.Name] += s.sparesFit(n, base.Usage, sz, ll)
			}
		}
		base.Usage, ll = less(base.Usage, base.spare, ll) // spare ones end for any of these
		for _, sz := range api.Sizes {
			used := base
			for {
				_, hot, shared, why := n.fit(n.capacity(true), used, sz, ll)
				if why != "" || hot {
					break
				}
				out[sz.Name]++
				used = used.with(sz, shared)
			}
		}
	}
	return out, spare
}
