package node

import (
	"runtime"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/vm"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// spareCPU is the CPU time the spare VMs had used at one time.
type spareCPU struct {
	used map[spareProc]time.Duration
	at   time.Time
}

type spareProc struct {
	sandbox string
	pid     int
}

// hostLoad is the load for the heartbeat. What the spare VMs use is free to
// others, so it does not count: the node would look busy and get no sandboxes.
func (n *Node) hostLoad() *proto.HostLoad {
	l := n.load.Sample()
	n.mu.Lock()
	defer n.mu.Unlock()
	last := n.spareCPU
	n.spareCPU = spareCPU{}
	spares := n.sparesLocked()
	pids, ok := n.drv.(vm.PIDer)
	if len(spares) == 0 || !ok {
		return l
	}
	now := spareCPU{used: map[spareProc]time.Duration{}, at: time.Now()}
	var used time.Duration
	for _, r := range spares {
		p := spareProc{r.id, pids.PID(r.id)}
		t := processCPU(p.pid)
		if t == 0 {
			continue // not known
		}
		now.used[p] = t
		if before, ok := last.used[p]; ok {
			used += max(0, t-before)
		}
	}
	n.spareCPU = now
	if l != nil {
		if used > 0 {
			l.CPUSpare = min(l.CPUBusy, float64(used)/float64(now.at.Sub(last.at))/float64(runtime.NumCPU()))
			l.CPUBusy -= l.CPUSpare
		}
		l.CPUPressure = nil // the spare VMs' own waiting is in it
	}
	return l
}
