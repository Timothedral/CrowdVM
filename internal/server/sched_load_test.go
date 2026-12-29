package server

import (
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/proto"
)

func TestAssess(t *testing.T) {
	c := proto.Capacity{VCPU: 8, MemoryMiB: 16384, DiskGiB: 500, MaxSandboxes: 4}
	sz := api.SizeSpec{Name: "t", VCPU: 2, MemoryMiB: 4096, DiskGiB: 50}
	idle := &liveLoad{CPU: 0.05, MemTotalMiB: 32768, MemAvailMiB: 30000, CPUPressure: -1, MemPressure: -1}

	if _, _, why := assess(c, proto.Usage{VCPU: 7}, sz, nil); why != "1 of 8 vCPUs free, 2 needed" {
		t.Fatalf("over vCPU: %q", why)
	}
	if _, _, why := assess(c, proto.Usage{VMs: 4}, sz, nil); why != "runs its maximum of 4 sandboxes" {
		t.Fatalf("over max sandboxes: %q", why)
	}
	empty, _, _ := assess(c, proto.Usage{}, sz, nil)
	booked, _, _ := assess(c, proto.Usage{VCPU: 4, MemoryMiB: 8192}, sz, nil)
	if !(empty > booked) {
		t.Fatalf("an emptier node scores higher: %v vs %v", empty, booked)
	}
	// An idle host scores like its reservations; a busy one lower, and hot.
	if s, hot, _ := assess(c, proto.Usage{}, sz, idle); s != empty || hot {
		t.Fatalf("idle host: %v %v (want %v)", s, hot, empty)
	}
	busy := *idle
	busy.CPU = 0.95
	if s, hot, why := assess(c, proto.Usage{}, sz, &busy); why != "" || !hot || s >= empty {
		t.Fatalf("busy host: %v %v %q", s, hot, why)
	}
	stall := *idle
	stall.MemPressure = 30
	if _, hot, _ := assess(c, proto.Usage{}, sz, &stall); !hot {
		t.Fatal("memory stalls make a host hot")
	}
	// Tasks that wait for a CPU tell of a busy host only when its CPU is in use.
	waits := *idle
	for cpu, want := range map[float64]bool{0.3: false, 0.7: true} {
		if waits.CPU, waits.CPUPressure = cpu, 40; waits.hot() != want {
			t.Fatalf("CPU pressure at %v: hot is not %v", cpu, want)
		}
	}
	// A saturated disk: idle CPU and free memory, but every task waits on I/O.
	disk := *idle
	disk.IOFull = 12
	if _, hot, _ := assess(c, proto.Usage{}, sz, &disk); !hot {
		t.Fatal("I/O stalls make a host hot")
	}
	disk.IOFull = -1 // older node: unknown
	if _, hot, _ := assess(c, proto.Usage{}, sz, &disk); hot {
		t.Fatal("unknown I/O pressure is not hot")
	}
	// The owner's programs use the memory: no new sandbox there.
	short := *idle
	short.MemAvailMiB = 1200
	if _, _, why := assess(c, proto.Usage{}, sz, &short); why != "host low on memory" {
		t.Fatalf("low memory: %q", why)
	}
	// No MemAvailable on the node (0): memory is not judged by it.
	unknown := *idle
	unknown.MemAvailMiB = 0
	if s, _, why := assess(c, proto.Usage{}, sz, &unknown); why != "" || s != empty {
		t.Fatalf("unmeasured memory: %v %q", s, why)
	}
	// Live memory use counts even with no bookings.
	used := *idle
	used.MemAvailMiB = 9000
	if s, _, _ := assess(c, proto.Usage{}, sz, &used); s >= empty {
		t.Fatalf("host memory in use: %v vs %v", s, empty)
	}
}

func TestNodeLoadSmoothing(t *testing.T) {
	var l nodeLoad
	now := time.Now()
	l.observe(nil, now) // older node: nothing
	if !l.at.IsZero() {
		t.Fatal("nil load recorded")
	}
	l.observe(&proto.HostLoad{CPUBusy: 0.1, MemTotalMiB: 1}, now)
	if l.cpu != 0.1 {
		t.Fatalf("first reading: %v", l.cpu)
	}
	l.observe(&proto.HostLoad{CPUBusy: 1, MemTotalMiB: 1}, now.Add(10*time.Second))
	rose := l.cpu
	l.observe(&proto.HostLoad{CPUBusy: 0.1, MemTotalMiB: 1}, now.Add(20*time.Second))
	if rose < 0.6 || l.cpu < rose-0.3 {
		t.Fatalf("rises fast, falls slowly: rose to %v, fell to %v", rose, l.cpu)
	}
	l.observe(&proto.HostLoad{CPUBusy: 0.2, MemTotalMiB: 1}, now.Add(time.Hour))
	if l.cpu != 0.2 {
		t.Fatalf("a reading after a gap starts over: %v", l.cpu)
	}
	c := &NodeConn{load: l}
	if c.liveLoad(now.Add(time.Hour+time.Second)) == nil || c.liveLoad(now.Add(2*time.Hour)) != nil {
		t.Fatal("fresh load used, stale load ignored")
	}
	if (*NodeConn)(nil).liveLoad(now) != nil {
		t.Fatal("offline node has no load")
	}
}

func TestNodeLoadIOPressure(t *testing.T) {
	var l nodeLoad
	now := time.Now()
	at := func(sec int) time.Time { return now.Add(time.Duration(sec) * time.Second) }
	io := func(full float64) *proto.HostLoad {
		return &proto.HostLoad{MemTotalMiB: 1, IOPressure: new(float64), IOFullPressure: &full}
	}
	l.observe(&proto.HostLoad{MemTotalMiB: 1}, at(0)) // older node: no I/O pressure
	c := &NodeConn{load: l}
	if ll := c.liveLoad(at(0)); ll.IOFull != -1 || ll.IOPressure != -1 || ll.hot() || c.loadJSON()["ioFullPressure"] != nil {
		t.Fatalf("unknown I/O pressure: %+v", ll)
	}
	l.observe(io(20), at(10))
	if l.ioFull != 20 {
		t.Fatalf("first I/O reading: %v", l.ioFull)
	}
	// A quiet moment does not make a saturated disk cool at once.
	l.observe(io(0), at(20))
	if c := (&NodeConn{load: l}); !c.liveLoad(at(20)).hot() {
		t.Fatalf("I/O stalls fall slowly: %v", l.ioFull)
	}
	for i := 3; i < 12; i++ {
		l.observe(io(0), at(10*i))
	}
	if c := (&NodeConn{load: l}); c.liveLoad(at(110)).hot() {
		t.Fatalf("a quiet disk cools down: %v", l.ioFull)
	}
}

func TestBootBackoff(t *testing.T) {
	s := &Server{}
	now := time.Now()
	at := func(min int) time.Time { return now.Add(time.Duration(min) * time.Minute) }
	if s.bootTimedOut("n", "a", at(0)) || s.backedOff("n", at(0)) {
		t.Fatal("one boot timeout is not a pattern")
	}
	if s.bootTimedOut("n", "b", at(120)) {
		t.Fatal("boot timeouts two hours apart are not a pattern")
	}
	if s.bootTimedOut("other", "c", at(121)) {
		t.Fatal("each node has its own record")
	}
	if !s.bootTimedOut("n", "c", at(210)) || !s.backedOff("n", at(269)) {
		t.Fatal("repeated boot timeouts back the node off for an hour")
	}
	if s.backedOff("n", at(270)) {
		t.Fatal("the backoff ends")
	}
	if !s.bootTimedOut("n", "d", at(275)) {
		t.Fatal("still bad after the backoff: one more timeout backs it off again")
	}
	// Retries of one sandbox do not extend it, however many there are.
	for _, min := range []int{280, 330, 380} {
		s.bootTimedOut("n", "d", at(min))
	}
	if s.backedOff("n", at(335)) {
		t.Fatal("one sandbox that never boots is not a bad node")
	}
	// The same sandboxes taking turns still show a bad node.
	for i, sb := range []string{"a", "b", "c", "a", "b", "c"} {
		if !s.bootTimedOut("n", sb, at(390+90*i)) {
			t.Fatalf("timeout %d: sandboxes taking turns back the node off", i)
		}
	}
}

// Where RAM and vCPUs are both gone, RAM is what a request really waits for.
func TestFitNamesTheRealLimit(t *testing.T) {
	c := proto.Capacity{VCPU: 8, MemoryMiB: 16384, DiskGiB: 500}
	n := &Node{Info: proto.NodeInfo{SharedCPU: true, Capacity: c}}
	used := booking{Usage: proto.Usage{VCPU: 8, MemoryMiB: 16384}, shared: 8}
	sz := api.SizeSpec{VCPU: 2, MemoryMiB: 4096, DiskGiB: 50}
	if _, _, shared, why := n.fit(c, used, sz, &liveLoad{}); shared || why != "0 of 16 GB RAM free, 4 needed" {
		t.Fatalf("shared %v: %q", shared, why)
	}
	used.MemoryMiB = 8192
	if _, _, shared, why := n.fit(c, used, sz, &liveLoad{}); shared || why != "0 of 8 vCPUs free, 2 needed, and sandboxes with 8 more vCPUs share its CPU already" {
		t.Fatalf("shared %v: %q", shared, why)
	}
}
