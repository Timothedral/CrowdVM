package node

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// The running sandboxes share what is left below the limit; the last of it is
// for those that do not hold more than the others.
func TestShareRoom(t *testing.T) {
	set := fakeDrive(t, 5, 500)
	n := diskTestNode(t)
	n.cfg.DiskGiB = 95
	d := n.drv.(*fakeDriver)
	run := func(id string, holdsGiB int64, state string) *vmRec {
		r := &vmRec{id: id, spec: spec(id), status: proto.VMStatus{SandboxID: id, State: state}, diskUsed: holdsGiB << 30}
		n.vms[id], d.vms[id] = r, &fakeVM{status: r.status}
		return r
	}
	var mu sync.Mutex
	var told []int64
	d.guest.room = func(w http.ResponseWriter, r proto.RoomRequest) {
		mu.Lock()
		defer mu.Unlock()
		told = append(told, r.Bytes>>30)
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "usedBytes": 0})
	}
	share := func(every time.Duration, want ...int64) {
		t.Helper()
		told = nil
		if d := n.shareRoom(context.Background()); d != every {
			t.Errorf("told again after %s, want %s", d, every)
		}
		if slices.Sort(told); !slices.Equal(told, want) {
			t.Errorf("told %v GiB, want %v", told, want)
		}
	}
	share(diskStateTTL)
	run("bx_1", 0, proto.VMRunning)
	share(diskStateTTL, 90)
	run("bx_2", 0, proto.VMStarting) // its share is kept for it
	share(diskStateTTL, 45)
	run("bx_2", 0, proto.VMRunning)
	set(n, 65, 500)
	share(diskStateTTL/5, 15, 15)
	set(n, 200, 500) // past the limit
	share(diskStateTTL/5, -53, -53)

	run("bx_1", 40, proto.VMRunning)
	run("bx_2", 3, proto.VMRunning)
	set(n, 91, 500)
	share(diskStateTTL/5, 2, 2)
	run("bx_1", 40, proto.VMRunning)
	run("bx_2", 3, proto.VMRunning)
	set(n, 93, 500)
	share(diskStateTTL/5, 0, 1)

	// A merge holds 20 GiB twice for a while: that is not taken from anybody.
	n.cfg.DiskGiB = 60
	run("bx_1", 0, proto.VMRunning)
	run("bx_2", 0, proto.VMRunning)
	set(n, 45, 500)
	share(diskStateTTL/5, 7, 7)
	d.merging.Store(20 << 30)
	for _, used := range []int64{45, 55, 65} {
		set(n, used, 500)
		share(diskStateTTL/5, 7, 7)
		if cp, _ := n.capacity(); cp.DiskShortGiB != 0 {
			t.Errorf("%d GiB used during a merge: short %d GiB", used, cp.DiskShortGiB)
		}
	}
	set(n, 69, 500) // 4 of them are the sandboxes' own
	share(diskStateTTL/5, 5, 5)
	set(n, 65, 14) // the drive itself has no more
	share(diskStateTTL/5, 2, 2)
	d.merging.Store(0)

	// A guest before 0.1.6 is left alone, and so is everyone while the drive
	// does not say how full it is.
	d.guest.room = nil
	share(diskStateTTL / 5)
	d.guest.room = func(http.ResponseWriter, proto.RoomRequest) { t.Error("told a room nobody measured") }
	dataDirFree = func(string) (uint64, error) { return 0, os.ErrInvalid }
	share(diskStateTTL)
}

// A limit nobody set only keeps new sandboxes out: the owner's own files must
// not take the space of the running ones while the drive has room.
func TestUnsetLimitDoesNotHoldRunningSandboxes(t *testing.T) {
	set := fakeDrive(t, 41, 89)
	h := start(t, func(c *Config) { c.DiskGiB = 0 })
	var told atomic.Int64
	h.guest.room = func(w http.ResponseWriter, r proto.RoomRequest) {
		told.Store(r.Bytes >> 30)
		w.Write([]byte(`{"ok":true}`))
	}
	h.srv.putImage("img1", []byte("base"))
	call(t, h.sess, "POST", "/v1/vms", spec("bx_1"))
	h.waitState(t, "bx_1", proto.VMRunning)
	setLimit := func(gib int) {
		h.node.cfgMu.Lock()
		h.node.cfg.DiskGiB = gib
		h.node.cfgMu.Unlock()
	}
	for _, c := range []struct{ used, free, unset, set int64 }{
		{41, 89, 79, 19},
		{41, 29, 19, 19}, // the owner's files grew: the automatic limit is 35 GiB
		{58, 12, 2, 2},
		{70, 12, 2, -10},
		{60, 10, 0, 0},
		{60, 4, 0, 0},
	} {
		for limit, want := range map[int]int64{0: c.unset, 60: c.set} {
			setLimit(limit)
			set(h.node, c.used, c.free)
			h.node.shareRoom(context.Background())
			if got := told.Load(); got != want {
				t.Errorf("disk %d, %d GiB used, %d free: told %d GiB, want %d", limit, c.used, c.free, got, want)
			}
		}
	}
	setLimit(0)
	set(h.node, 41, 29)
	if resp, body := call(t, h.sess, "POST", "/v1/vms", spec("bx_2")); resp.StatusCode < 400 || !strings.Contains(string(body), "of the 35 GiB it may use") {
		t.Errorf("a new sandbox past the automatic limit: %d %s", resp.StatusCode, body)
	}
}

// What a guest answers is kept for the next round.
func TestShareRoomLearnsWhatASandboxHolds(t *testing.T) {
	fakeDrive(t, 5, 500)
	h := start(t, func(c *Config) { c.DiskGiB = 60 })
	h.guest.room = func(w http.ResponseWriter, r proto.RoomRequest) { w.Write([]byte(`{"ok":true,"usedBytes":7}`)) }
	h.srv.putImage("img1", []byte("base"))
	call(t, h.sess, "POST", "/v1/vms", spec("bx_1"))
	h.waitState(t, "bx_1", proto.VMRunning)
	h.node.shareRoom(context.Background())
	h.guest.room = func(w http.ResponseWriter, r proto.RoomRequest) { w.Write([]byte(`{"ok":true}`)) }
	h.node.shareRoom(context.Background())
	h.node.mu.Lock()
	defer h.node.mu.Unlock()
	if got := h.node.vms["bx_1"].diskUsed; got != 7 {
		t.Fatalf("holds %d", got)
	}
}
