package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/bench"
	"github.com/crowdvm/crowdvm/internal/node/vm"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// The owner says one thing: how much real space CrowdVM may use on the drive
// (setting `disk`), everything it keeps included: images, snapshots and the
// disks of sandboxes. Unset, it is half of what the drive would have free
// without CrowdVM, so it shrinks when the owner fills the drive. The limit is
// never more than the drive can give above `disk-reserve`.
//
// A sandbox's disk size is no use of that space: its overlay holds only what
// it wrote. The sizes of running sandboxes may add up to
// proto.DiskSizesPerGiB times the space still left, so fewer start as they
// grow. Past the limit nothing is stopped or deleted; only new sandboxes stay
// out, and when the owner set the limit, the running ones see that their disk
// has no free space left (shareRoom). A limit nobody set does not hold them
// back: they may write until only `disk-reserve` is left. A resume whose layers
// are all here needs no new space and only has to fit above `disk-reserve`
// (Capacity.ResumeDiskGiB). With little room left the server erases copies here
// that it stores itself
// (Capacity.DiskShortGiB).
// Should the drive get full all the same, because its owner fills it, the
// driver pauses the VMs that write until there is room (vm/qemu/diskguard.go).

const (
	defaultDiskReserveGiB = 10
	minDiskHeadroom       = 2 << 30 // real space a resume needs at least, and each running sandbox
	minNewGiB             = 13      // ... and a new sandbox: the smallest disk, 51 GiB, / DiskSizesPerGiB
	anyDiskGiB            = 1 << 20 // more than all sandbox sizes together
	diskStateTTL          = 10 * time.Second
	littleRoom            = 20 << 30 // per sandbox: a fast drive takes that in diskStateTTL
	maxGuardGiB           = 40       // of disk-reserve that the driver's pauses go by
)

// DiskState is the node's real disk accounting (status UI, admission).
type DiskState struct {
	UsedBytes  int64 `json:"usedBytes"` // node data dir: images, snapshots, overlays
	LimitBytes int64 `json:"limitBytes"`
	FreeBytes  int64 `json:"freeBytes"` // free on the data dir's filesystem
	ReserveGiB int   `json:"reserveGiB"`
	// Full: why no new sandbox fits ("" while one does).
	Full string `json:"full,omitempty"`
	left int64  // what the running sandboxes may still write (below 0: they are past it)
	copy int64  // of UsedBytes: what merges hold twice for now, no use of the limit
	err  error  // the drive did not say how much is free
}

// leftGiB is the space left below the limit in the whole GiB everybody sees:
// the server works with the same numbers.
func (ds DiskState) leftGiB() int {
	return max(0, int(ds.LimitBytes>>30)-int(ds.UsedBytes>>30))
}

// String is the one sentence every place shows.
func (ds DiskState) String() string {
	return fmt.Sprintf("%d of %d GiB used, %d GiB free on the drive", ds.UsedBytes>>30, ds.LimitBytes>>30, ds.FreeBytes>>30)
}

// room is the free space on the host above the owner's reserve.
func (ds DiskState) room() int64 { return ds.FreeBytes - int64(ds.ReserveGiB)<<30 }

// Disk returns the latest measurement (roomLoop repeats it): heartbeats and
// CreateVM do not wait for the drive.
func (n *Node) Disk() DiskState {
	n.diskMu.Lock()
	ds, measured := n.disk, !n.diskAt.IsZero()
	n.diskMu.Unlock()
	if !measured {
		return n.refreshDisk()
	}
	return ds
}

func (n *Node) refreshDisk() DiskState {
	merging := int64(0)
	if dp, ok := n.drv.(vm.DiskPauser); ok {
		merging = dp.Merging()
	}
	ds := MeasureDisk(n.config())
	n.diskMu.Lock()
	defer n.diskMu.Unlock()
	if merging == 0 {
		n.unmerged = ds.UsedBytes
	}
	ds.copy = min(merging, max(0, ds.UsedBytes-n.unmerged))
	ds.left = min(ds.left+ds.copy, max(0, ds.room()))
	if ds.err == nil || n.diskAt.IsZero() { // else the last answer is the better one
		n.disk = ds
	}
	n.diskAt = time.Now()
	return ds
}

// roomLoop measures the disk and tells the running sandboxes how much room
// there is for them.
func (n *Node) roomLoop(ctx context.Context) {
	for wait := time.Duration(0); sleepCtx(ctx, wait); {
		wait = n.shareRoom(ctx)
	}
}

// shareRoom splits the space left for the running sandboxes evenly among them:
// each can use its share without asking and all of them together keep to it.
// One that writes a lot gets a new share of the rest every time; the last
// minDiskHeadroom per sandbox is only for those that do not hold more than the
// average, so a sandbox that fills the node does not stop the others. It returns
// when to do it again.
//
// A guest holds back the rest of its disk (guest/room.go). One started by an
// older node does not know the call and keeps its whole disk, as before.
func (n *Node) shareRoom(ctx context.Context) time.Duration {
	ds := n.refreshDisk()
	var tell []*vmRec
	var holds []int64
	running, all, known := int64(0), int64(0), int64(0)
	n.mu.Lock()
	for _, r := range n.vms {
		if active(r.status.State) {
			running++
		}
		if r.status.State == proto.VMRunning && !r.unhealthy {
			tell, holds = append(tell, r), append(holds, r.diskUsed)
			if r.diskUsed > 0 {
				all += r.diskUsed
				known++
			}
		}
	}
	n.mu.Unlock()
	if ds.err != nil || running == 0 {
		return diskStateTTL
	}
	share := ds.left / running
	var wg sync.WaitGroup
	for i, r := range tell {
		room := share
		if share < minDiskHeadroom && known > 1 && holds[i] > all/known {
			room = min(share, 0)
		}
		wg.Go(func() { n.tellRoom(ctx, r, room) })
	}
	wg.Wait()
	if share < littleRoom {
		return diskStateTTL / 5
	}
	return diskStateTTL
}

func (n *Node) tellRoom(ctx context.Context, r *vmRec, room int64) {
	addr, err := n.drv.GuestAddr(r.id)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp, err := doReq(ctx, &http.Client{Transport: n.guestHTTP}, "POST", "http://"+addr+"/v1/internal/room",
		jsonBody(proto.RoomRequest{Bytes: room}), http.Header{"Authorization": {"Bearer " + r.spec.Guest.Token}})
	if err != nil {
		n.log.Debug("sandbox not told its room", "sandbox", r.id, "err", err)
		return
	}
	defer resp.Body.Close()
	var got struct{ UsedBytes int64 }
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&got) == nil && got.UsedBytes > 0 { // else what it said before
		n.mu.Lock()
		r.diskUsed = got.UsedBytes
		n.mu.Unlock()
	}
}

// MeasureDisk works out the disk accounting for c. It walks the data dir.
func MeasureDisk(c Config) DiskState {
	used := dirSize(c.DataDir)
	free, err := dataDirFree(c.DataDir)
	ds := DiskState{UsedBytes: used, FreeBytes: int64(free), ReserveGiB: c.DiskReserve(), err: err}
	limit, room := int64(c.DiskGiB)<<30, max(0, ds.room())
	ds.left = min(limit-used, room)
	if limit <= 0 { // nobody set it
		limit, ds.left = (ds.FreeBytes+used)/2, room
	}
	ds.LimitBytes = min(limit, used+room)
	switch {
	case ds.leftGiB() >= minNewGiB:
	case limit-used <= ds.room():
		ds.Full = fmt.Sprintf("CrowdVM uses %.1f of the %d GiB it may use (setting disk)", float64(used)/(1<<30), limit>>30)
	default:
		ds.Full = fmt.Sprintf("the drive has %.1f GiB free and %d GiB of it stay free (setting disk-reserve)", float64(ds.FreeBytes)/(1<<30), ds.ReserveGiB)
	}
	return ds
}

// capacity is the capacity advertised to the server. How much disk is left is
// in the reported usage; a server before 0.1.6 does not look at that, so it
// gets a figure that calls no usual size impossible, and CreateVM decides.
func (n *Node) capacity() (proto.Capacity, DiskState) {
	cp, ds := n.config().Capacity(), n.Disk()
	cp.DiskGiB = max(1000, int(ds.LimitBytes>>30)*proto.DiskSizesPerGiB)
	if ds.room() >= minDiskHeadroom {
		cp.ResumeDiskGiB = anyDiskGiB
	}
	need := minDiskHeadroom * int64(max(1, n.Usage().VMs))
	if left := min(ds.LimitBytes-ds.UsedBytes+ds.copy, ds.room()); left < need && ds.err == nil {
		cp.DiskShortGiB = int((2*need - left + 1<<30 - 1) >> 30) // room again, and then some
	}
	return cp, ds
}

// reportedUsage is Usage with the real disk use, for the server (a limit of 0
// would mean a node before 0.1.6).
func (n *Node) reportedUsage() proto.Usage {
	u, ds := n.Usage(), n.Disk()
	u.DiskUsedGiB, u.DiskLimitGiB, u.DiskFreeGiB = int(ds.UsedBytes>>30), max(1, int(ds.LimitBytes>>30)), int(ds.FreeBytes>>30)
	u.DiskLimitSet = n.config().DiskGiB > 0
	return u
}

// dataDirFree is bench.DataDirFree, a variable for tests.
var dataDirFree = bench.DataDirFree

// dirSize sums the space the files under dir take. A variable for tests.
var dirSize = func(dir string) int64 {
	var n int64
	// WalkDir enters a link, or a junction on Windows, only with the separator.
	filepath.WalkDir(dir+string(filepath.Separator), func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += bench.Allocated(path, fi)
			}
		}
		return nil
	})
	return n
}
