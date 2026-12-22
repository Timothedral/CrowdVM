package node

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// With little room left, below the limit or on the drive, the server hears how
// much of what it stores itself should go; a drive that does not answer is not
// taken for a full one.
func TestLittleRoomTellsTheServer(t *testing.T) {
	set := fakeDrive(t, 5, 200)
	n := diskTestNode(t)
	n.cfg.DiskGiB = 60
	for _, c := range []struct {
		used, free int64
		short      int
	}{{5, 200, 0}, {58, 200, 0}, {59, 200, 3}, {70, 200, 14}, {5, 11, 3}, {5, 4, 10}} {
		set(n, c.used, c.free)
		if cp, _ := n.capacity(); cp.DiskShortGiB != c.short {
			t.Errorf("%d of 60 GiB used, %d free: short %d GiB, want %d", c.used, c.free, cp.DiskShortGiB, c.short)
		}
	}
	dataDirFree = func(string) (uint64, error) { return 0, os.ErrInvalid }
	n.diskAt = time.Time{}
	if cp, _ := n.capacity(); cp.DiskShortGiB != 0 {
		t.Errorf("no answer: short %d GiB", cp.DiskShortGiB)
	}
}

// A paused sandbox is not saved or restarted, and stopped only once its guest
// could write what it holds; force stops it at once.
func TestStopOfAPausedSandboxLosesNothing(t *testing.T) {
	h := start(t, nil)
	h.srv.putImage("img1", []byte("base"))
	p := h.drv
	run := func(id string) {
		if resp, body := call(t, h.sess, "POST", "/v1/vms", spec(id)); resp.StatusCode != 202 {
			t.Fatalf("create: %d %s", resp.StatusCode, body)
		}
		h.waitState(t, id, proto.VMRunning)
	}
	pause := func(id, why string) {
		p.paused.Store(why != "")
		h.node.onDriverStatus(proto.VMStatus{SandboxID: id, State: proto.VMRunning, GuestReady: why == "", Paused: why})
	}
	run("bx_1")
	pause("bx_1", proto.PausedDiskFull)
	h.guest.noStop.Store(true)
	for _, c := range []string{"snapshot", "restart", "stop"} {
		var body any
		if c == "stop" {
			body = proto.StopRequest{SnapshotID: "snap_1"}
		}
		if resp, b := call(t, h.sess, "POST", "/v1/vms/bx_1/"+c, body); resp.StatusCode < 400 || !strings.Contains(string(b), "drive is nearly full") {
			t.Errorf("%s of a paused sandbox: %d %s", c, resp.StatusCode, b)
		}
	}
	if st, ok := p.Status("bx_1"); !ok || st.State != proto.VMRunning || !p.once.Load() {
		t.Fatalf("after the refused stop: %+v, it may write: %v", st, p.once.Load())
	}
	h.guest.noStop.Store(false) // now there is room for its data
	if resp, b := call(t, h.sess, "POST", "/v1/vms/bx_1/stop", proto.StopRequest{SnapshotID: "snap_1"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("stop: %d %s", resp.StatusCode, b)
	}
	pause("bx_1", "")
	run("bx_2")
	pause("bx_2", proto.PausedDiskFull)
	h.guest.noStop.Store(true)
	if resp, b := call(t, h.sess, "POST", "/v1/vms/bx_2/stop", proto.StopRequest{SnapshotID: "snap_2", Force: true}); resp.StatusCode != http.StatusOK {
		t.Fatalf("forced stop: %d %s", resp.StatusCode, b)
	}
}

// The drive gets full while the guest of a running sandbox saves what it holds
// for a stop: the machine must not be halted with the rest unwritten, also not
// when it went on again before the guest ran out of time.
func TestStopPausedOnTheWayLosesNothing(t *testing.T) {
	h := start(t, nil)
	h.srv.putImage("img1", []byte("base"))
	if resp, body := call(t, h.sess, "POST", "/v1/vms", spec("bx_1")); resp.StatusCode != 202 {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	h.waitState(t, "bx_1", proto.VMRunning)
	h.guest.onStop = func() { h.drv.held.Store(true); h.guest.noStop.Store(true) }
	resp, b := call(t, h.sess, "POST", "/v1/vms/bx_1/stop", proto.StopRequest{SnapshotID: "snap_1"})
	if resp.StatusCode < 400 || !strings.Contains(string(b), "drive is nearly full") {
		t.Fatalf("stop: %d %s", resp.StatusCode, b)
	}
	if st, ok := h.drv.Status("bx_1"); !ok || st.State != proto.VMRunning {
		t.Fatalf("halted: %+v", st)
	}
}

// The server restarts during a stop: the guest still gets its time to save.
func TestStopWithoutItsCallerWaitsForTheGuest(t *testing.T) {
	h := start(t, nil)
	h.srv.putImage("img1", []byte("base"))
	if resp, body := call(t, h.sess, "POST", "/v1/vms", spec("bx_1")); resp.StatusCode != 202 {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	h.waitState(t, "bx_1", proto.VMRunning)
	ctx, cancel := context.WithCancel(context.Background())
	h.guest.onStop = func() {
		cancel()
		time.Sleep(300 * time.Millisecond)
		if st, _ := h.drv.Status("bx_1"); st.State != proto.VMRunning {
			t.Errorf("halted while its guest saved: %+v", st)
		}
	}
	if _, err := h.node.StopVM(ctx, "bx_1", proto.StopRequest{SnapshotID: "snap_1"}); err != nil {
		t.Fatal(err)
	}
}
