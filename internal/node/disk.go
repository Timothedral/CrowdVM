package node

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/bench"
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
// out. A resume whose layers are all here needs no new space and only has to
// fit above `disk-reserve` (Capacity.ResumeDiskGiB). With little room left the
// server erases copies here that it stores itself (Capacity.DiskShortGiB).
// Should the drive get full all the same, because its owner fills it, the
// driver pauses the VMs that write until there is room (vm/qemu/diskguard.go).

const (
	defaultDiskReserveGiB = 10
	minDiskHeadroom       = 2 << 30 // real space a resume needs at least
	minNewGiB             = 13      // ... and a new sandbox: the smallest disk, 51 GiB, / DiskSizesPerGiB
	anyDiskGiB            = 1 << 20 // more than all sandbox sizes together
	diskStateTTL          = 10 * time.Second
	maxGuardGiB           = 40 // of disk-reserve that the driver's pauses go by
)

// DiskState is the node's real disk accounting (status UI, admission).
type DiskState struct {
	UsedBytes     int64 `json:"usedBytes"` // node data dir: images, snapshots, overlays
	LimitBytes    int64 `json:"limitBytes"`
	FreeBytes     int64 `json:"freeBytes"` // free on the data dir's filesystem
	ReserveGiB    int   `json:"reserveGiB"`
	HeadroomBytes int64 `json:"headroomBytes"` // real space left below the limit
	// Full: why no new sandbox fits ("" while one does).
	Full string `json:"full,omitempty"`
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

// Disk returns the current disk accounting. A value older than
// diskStateTTL is returned as is and refreshed in the background: the
// heartbeat reads it, and walking the data dir stalls with the disk.
func (n *Node) Disk() DiskState {
	n.diskMu.Lock()
	defer n.diskMu.Unlock()
	if n.diskAt.IsZero() { // nothing measured yet
		n.disk, n.diskAt = MeasureDisk(n.config()), time.Now()
	} else if time.Since(n.diskAt) >= diskStateTTL && !n.diskBusy {
		n.diskBusy = true
		go func() {
			ds := MeasureDisk(n.config())
			n.diskMu.Lock()
			if ds.err == nil { // else the last answer is the better one
				n.disk = ds
			}
			n.diskAt, n.diskBusy = time.Now(), false
			n.diskMu.Unlock()
		}()
	}
	return n.disk
}

// MeasureDisk works out the disk accounting for c. It walks the data dir.
func MeasureDisk(c Config) DiskState {
	used := dirSize(c.DataDir)
	free, err := dataDirFree(c.DataDir)
	ds := DiskState{UsedBytes: used, FreeBytes: int64(free), ReserveGiB: c.DiskReserve(), err: err}
	limit := int64(c.DiskGiB) << 30
	if limit <= 0 {
		limit = (ds.FreeBytes + used) / 2
	}
	ds.LimitBytes = min(limit, used+max(0, ds.room()))
	ds.HeadroomBytes = max(0, ds.LimitBytes-used)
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
	if left := min(ds.LimitBytes-ds.UsedBytes, ds.room()); left < minDiskHeadroom && ds.err == nil {
		cp.DiskShortGiB = int((2*minDiskHeadroom - left + 1<<30 - 1) >> 30) // room again, and then some
	}
	return cp, ds
}

// reportedUsage is Usage with the real disk use, for the server (a limit of 0
// would mean a node before 0.1.6).
func (n *Node) reportedUsage() proto.Usage {
	u, ds := n.Usage(), n.Disk()
	u.DiskUsedGiB, u.DiskLimitGiB, u.DiskFreeGiB = int(ds.UsedBytes>>30), max(1, int(ds.LimitBytes>>30)), int(ds.FreeBytes>>30)
	return u
}

// dataDirFree is bench.DataDirFree, a variable for tests.
var dataDirFree = bench.DataDirFree

// dirSize sums the space the files under dir take. A variable for tests.
var dirSize = func(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += allocated(path, fi)
			}
		}
		return nil
	})
	return n
}
