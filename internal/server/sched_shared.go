package server

// Sandboxes on shared CPU time. Booked vCPUs are idle much of the time, so a
// node whose vCPUs are all booked still takes ordinary sandboxes while its CPU
// has idle threads. Such a sandbox books no vCPUs and gets a smaller part of
// the CPU when the booked ones want all of it (VMSpec.SharedCPU). Everything
// else is as usual: it keeps its disk and never ends for another sandbox,
// unlike a spare one (spare.go). Nobody has to ask for it.

import (
	"fmt"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/proto"
)

const (
	// sharedPenalty: more than load, benchmark and image scores together, so
	// free vCPUs come first; less than hotPenalty, as those of a busy host help less.
	sharedPenalty = 300

	// startingFor is how long a new sandbox counts as using all its vCPUs: the
	// measured load does not show its work yet.
	startingFor = time.Minute
)

// booking is what the sandboxes placed on a node take of it.
type booking struct {
	proto.Usage             // VCPU: the booked ones
	shared      int         // vCPUs of the sandboxes on shared CPU time
	starting    int         // vCPUs placed within startingFor, without spare ones: those make way
	spare       proto.Usage // the part of Usage that spare sandboxes have (no vCPUs)
}

func sharesCPU(sb *Sandbox) bool { return sb.Extra["sharedCpu"] == true }

// threads is how many hardware threads n has.
func (n *Node) threads() int {
	if t := n.Info.Bench.CPU.Threads; t > 0 {
		return t
	}
	return n.capacity(true).VCPU // no benchmark yet
}

// fit is assess, and where only free vCPUs are missing it looks for idle ones:
// shared says that the sandbox would run on those. At least half of the threads
// it asks for must be idle, else it is better off waiting.
func (n *Node) fit(c proto.Capacity, used booking, sz api.SizeSpec, ll *liveLoad) (score float64, hot, shared bool, why string) {
	score, hot, why = assess(c, used.Usage, sz, ll)
	if used.VCPU+sz.VCPU <= c.VCPU || sz.VCPU > c.VCPU || !n.Info.SharedCPU || ll == nil {
		return score, hot, false, why
	}
	u := used.Usage
	u.VCPU = min(used.shared, c.VCPU-sz.VCPU)
	score, hot, other := assess(c, u, sz, ll) // for all but the vCPUs
	busy := max(ll.CPU, ll.CPUNow)
	switch idle := (1-busy)*float64(n.threads()) - float64(used.starting); {
	case other != "":
		return 0, false, false, other
	case used.shared+sz.VCPU > c.VCPU:
		return 0, false, false, fmt.Sprintf("%s, and sandboxes with %d more vCPUs share its CPU already", why, used.shared)
	case 2*idle < float64(sz.VCPU):
		return 0, false, false, fmt.Sprintf("%s, and too little of its CPU is idle (%.0f%% in use, %d vCPUs just started)", why, 100*busy, used.starting)
	}
	return score, hot, true, ""
}

// with is b once a sandbox of size sz is there too.
func (b booking) with(sz api.SizeSpec, shared bool) booking {
	if shared {
		b.shared += sz.VCPU
	} else {
		b.VCPU += sz.VCPU
	}
	b.starting += sz.VCPU
	b.MemoryMiB, b.DiskGiB, b.VMs = b.MemoryMiB+sz.MemoryMiB, b.DiskGiB+sz.DiskGiB, b.VMs+1
	return b
}
