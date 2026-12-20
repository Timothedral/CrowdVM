package node

import (
	"context"
	"sync"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/vm"
)

// Disk wear: what the data dir's disk and each sandbox's qemu read and
// wrote over the last day. The counters come from /sys/block/<disk>/stat
// and /proc/<pid>/io (Linux only): kernel memory, no disk I/O. Status and
// a 5-minute loop sample them; nothing here is on the heartbeat.

const (
	ioWindow = 24 * time.Hour  // what DiskIO reports
	ioStep   = 5 * time.Minute // spacing of the points kept
)

// DiskIO is what a disk or a sandbox read and wrote, over the last Seconds
// (a day, or less while the node or the sandbox's process is younger; more
// when the disk's counters since boot are the only earlier point).
type DiskIO struct {
	Device       string `json:"device,omitempty"` // the data dir's disk, e.g. nvme0n1 (node only)
	ReadBytes    uint64 `json:"readBytes"`
	WrittenBytes uint64 `json:"writtenBytes"`
	Seconds      int64  `json:"seconds"`
}

type ioPoint struct {
	at     time.Duration // since boot
	rd, wr uint64
}

// ioSeries turns the raw byte counters of a source (a disk since boot, a
// qemu process since it started) into bytes moved over the last day, across
// restarts of the source.
type ioSeries struct {
	run  uint64    // which run of the source the counters are from (qemu's start in ticks after boot)
	raw  ioPoint   // the counters last read
	base ioPoint   // what the source's earlier runs counted
	pts  []ioPoint // cumulative; ioStep apart, except the last
}

// add records the counters rd, wr of run of the source, read at now. start
// is when the run's counters were zero. Both are time since boot, which
// counts suspend and does not move when the clock is set.
func (s *ioSeries) add(now, start time.Duration, run, rd, wr uint64) {
	var last ioPoint
	if n := len(s.pts); n > 0 {
		last = s.pts[n-1]
	}
	if len(s.pts) == 0 || run != s.run || rd < s.raw.rd || wr < s.raw.wr { // first sample, or counting from zero again
		s.run, s.base = run, last
		s.pts = append(s.pts, ioPoint{max(start, last.at), last.rd, last.wr})
	}
	s.raw = ioPoint{rd: rd, wr: wr}
	p := ioPoint{now, s.base.rd + rd, s.base.wr + wr}
	if n := len(s.pts); n >= 2 && s.pts[n-1].at-s.pts[n-2].at < ioStep {
		s.pts[n-1] = p
	} else {
		s.pts = append(s.pts, p)
	}
	for len(s.pts) > 1 && s.pts[1].at <= now-ioWindow {
		s.pts = s.pts[1:]
	}
}

func (s *ioSeries) day() *DiskIO {
	if len(s.pts) < 2 {
		return nil
	}
	a, b := s.pts[0], s.pts[len(s.pts)-1]
	return &DiskIO{ReadBytes: b.rd - a.rd, WrittenBytes: b.wr - a.wr, Seconds: int64((b.at - a.at) / time.Second)}
}

type ioStats struct {
	mu     sync.Mutex
	looked bool
	disk   string // "" when the data dir is not on one plain disk
	host   ioSeries
	vms    map[string]*ioSeries
}

// sampleIO reads the counters now and returns the data dir's disk and each
// running sandbox's I/O over the last day (nil where unknown).
func (n *Node) sampleIO() (*DiskIO, map[string]*DiskIO) {
	now := uptime()
	n.mu.Lock()
	ids := make([]string, 0, len(n.vms))
	for id := range n.vms {
		ids = append(ids, id)
	}
	n.mu.Unlock()
	pids := map[string]int{}
	if p, ok := n.drv.(vm.PIDer); ok {
		for _, id := range ids {
			pids[id] = p.PID(id)
		}
	}
	s := &n.io
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.looked {
		s.looked, s.disk = true, dataDisk(n.config().DataDir)
	}
	if now == 0 {
		return nil, nil
	}
	var host *DiskIO
	if rd, wr, ok := diskBytes(s.disk); ok {
		s.host.add(now, 0, 0, rd, wr)
		if host = s.host.day(); host != nil {
			host.Device = s.disk
		}
	}
	vms := map[string]*DiskIO{}
	next := map[string]*ioSeries{} // deleted sandboxes drop out
	for _, id := range ids {
		ser := s.vms[id]
		if ser == nil {
			ser = &ioSeries{}
		}
		next[id] = ser
		if ticks, rd, wr, ok := procIO(pids[id]); ok {
			// USER_HZ is 100 on every architecture Linux nodes run on.
			ser.add(now, time.Duration(ticks)*10*time.Millisecond, ticks, rd, wr)
			if d := ser.day(); d != nil {
				vms[id] = d
			}
		}
	}
	s.vms = next
	return host, vms
}

// ioLoop samples I/O every ioStep, so the day's points exist when nobody
// looks at the status.
func (n *Node) ioLoop(ctx context.Context) {
	t := time.NewTicker(ioStep)
	defer t.Stop()
	for {
		n.sampleIO()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
