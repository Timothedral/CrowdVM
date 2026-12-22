package node

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"sync"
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

	// A guest before 0.1.6 is left alone, and so is everyone while the drive
	// does not say how full it is.
	d.guest.room = nil
	share(diskStateTTL / 5)
	d.guest.room = func(http.ResponseWriter, proto.RoomRequest) { t.Error("told a room nobody measured") }
	dataDirFree = func(string) (uint64, error) { return 0, os.ErrInvalid }
	share(diskStateTTL)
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
