package server

import (
	"testing"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// Sandbox sizes count against the space left, but a node short of disk right
// now is no reason to call a size impossible: that goes by its limit.
func TestDiskCapacity(t *testing.T) {
	c := proto.Capacity{VCPU: 16, MemoryMiB: 65536, DiskGiB: 1000, ResumeDiskGiB: 1 << 20}
	for _, k := range []struct {
		u          proto.Usage
		ever, left int
	}{
		{proto.Usage{DiskLimitGiB: 60, DiskUsedGiB: 47}, 240, 52},
		{proto.Usage{DiskLimitGiB: 60, DiskUsedGiB: 70}, 240, 0},
		{proto.Usage{DiskGiB: 51}, 1000, 1000}, // a node before 0.1.6
	} {
		n := &Node{ID: "n", Info: proto.NodeInfo{Capacity: c}, Usage: k.u}
		if ever, left := n.capacity(false).DiskGiB, n.capacity(true).DiskGiB; ever != k.ever || left != k.left {
			t.Errorf("%+v: sizes up to %d, now %d; want %d, %d", k.u, ever, left, k.ever, k.left)
		}
		if h := (schedReq{Resume: true}).onHolder(n, n.capacity(true)); h.DiskGiB != 1<<20 {
			t.Errorf("%+v: a resume where the disk lies gets %d GiB", k.u, h.DiskGiB)
		}
	}
	small, _ := api.SizeByName("small")
	n := &Node{Info: proto.NodeInfo{Capacity: c}, Usage: proto.Usage{DiskLimitGiB: 60, DiskUsedGiB: 47}}
	if _, _, why := assess(n.capacity(true), proto.Usage{}, small, nil); why != "" {
		t.Errorf("13 GiB left refuse a small sandbox: %s", why)
	}
	if _, _, why := assess(n.capacity(true), proto.Usage{DiskGiB: 51}, small, nil); why == "" {
		t.Error("a second one fits too")
	}
}
