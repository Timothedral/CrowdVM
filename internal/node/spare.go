package node

import (
	"runtime"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/vm"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// spareCPU is the CPU time a spare VM had used at one time.
type spareCPU struct {
	pid  int
	used time.Duration
	at   time.Time
}

// hostLoad is the load for the heartbeat. What a spare VM uses is free to
// others, so it does not count: the node would look busy and get no sandboxes.
func (n *Node) hostLoad() *proto.HostLoad {
	l := n.load.Sample()
	n.mu.Lock()
	defer n.mu.Unlock()
	last := n.spareCPU
	n.spareCPU = spareCPU{}
	r := n.spareLocked()
	pids, ok := n.drv.(vm.PIDer)
	if r == nil || !ok {
		return l
	}
	pid := pids.PID(r.id)
	now := spareCPU{pid: pid, used: processCPU(pid), at: time.Now()}
	n.spareCPU = now
	if l != nil {
		if last.pid == pid && now.used > last.used {
			l.CPUSpare = min(l.CPUBusy, float64(now.used-last.used)/float64(now.at.Sub(last.at))/float64(runtime.NumCPU()))
			l.CPUBusy -= l.CPUSpare
		}
		l.CPUPressure = nil // the spare VM's own waiting is in it
	}
	return l
}
