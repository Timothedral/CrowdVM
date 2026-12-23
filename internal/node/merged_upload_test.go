package node

import (
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// #20: a layer the driver erased after a merge stops uploading at once,
// without waiting for the server's DELETE (a full server never sent one).
func TestMergedLayerUploadStops(t *testing.T) {
	h := start(t, nil)
	h.srv.putImage("img1", []byte("base"))
	call(t, h.sess, "POST", "/v1/vms", spec("bx_merge"))
	h.waitState(t, "bx_merge", proto.VMRunning)
	hold := make(chan struct{})
	defer close(hold)
	h.srv.mu.Lock()
	h.srv.holdPut = hold
	h.srv.mu.Unlock()
	call(t, h.sess, "POST", "/v1/vms/bx_merge/snapshot", proto.SnapshotRequest{SnapshotID: "snap_layer"})
	waitFor(t, "upload started", func() bool {
		h.srv.mu.Lock()
		defer h.srv.mu.Unlock()
		return h.srv.puts > 0
	})
	// The next snapshot merges snap_layer and the driver erases it (the
	// qemu store does so for periodic layers nothing builds on).
	h.drv.mu.Lock()
	h.drv.supersede = []string{"snap_layer"}
	h.drv.vms["bx_merge"].top = ""
	h.drv.mu.Unlock()
	h.drv.store.DeleteSnapshot("snap_layer")
	call(t, h.sess, "POST", "/v1/vms/bx_merge/snapshot", proto.SnapshotRequest{SnapshotID: "snap_merged"})
	waitQuietUpload(t, h.node, "snap_layer")
	if evs := h.srv.eventsOf(proto.EvSnapshotFailed); len(evs) != 0 {
		t.Fatalf("merged-away upload reported failure: %+v", evs)
	}
}

// #20: a layer the server has no room for waits instead of being hashed and
// offered each time the server asks, and node status says why. Layers of
// other sandboxes still upload: "no room" depends on the layer's size.
func TestLayerWithoutRoomWaitsAlone(t *testing.T) {
	h := start(t, nil)
	h.srv.putImage("img1", []byte("base"))
	for _, id := range []string{"bx_big", "bx_small"} {
		call(t, h.sess, "POST", "/v1/vms", spec(id))
		h.waitState(t, id, proto.VMRunning)
	}
	setNoRoom := func(ids map[string]bool) {
		h.srv.mu.Lock()
		h.srv.noRoom = ids
		h.srv.mu.Unlock()
	}
	setNoRoom(map[string]bool{"snap_big": true})
	puts := func() int {
		h.srv.mu.Lock()
		defer h.srv.mu.Unlock()
		return h.srv.puts
	}
	failed := func(n int) func() bool {
		return func() bool { return len(h.srv.eventsOf(proto.EvSnapshotFailed)) == n }
	}
	stored := func(id string) func() bool {
		return func() bool {
			h.srv.mu.Lock()
			defer h.srv.mu.Unlock()
			_, ok := h.srv.snaps[id]
			return ok
		}
	}
	ask := func(id string) {
		t.Helper()
		if resp, body := call(t, h.sess, "POST", "/v1/snapshots/"+id+"/upload", nil); resp.StatusCode != 202 {
			t.Fatalf("upload request: %d %s", resp.StatusCode, body)
		}
	}
	snap := func(sandbox, id string) {
		t.Helper()
		if resp, body := call(t, h.sess, "POST", "/v1/vms/"+sandbox+"/snapshot", proto.SnapshotRequest{SnapshotID: id}); resp.StatusCode != 200 {
			t.Fatalf("snapshot: %d %s", resp.StatusCode, body)
		}
	}
	snap("bx_big", "snap_big")
	waitFor(t, "snap_big failed", failed(1))

	// The server asks again and a periodic layer on top is taken: both wait.
	ask("snap_big")
	periodic, err := h.node.SnapshotVM(t.Context(), "bx_big", "", false)
	if err != nil {
		t.Fatal(err)
	}
	waitQuiet(t, h.node)
	ask(periodic.ID)
	waitQuiet(t, h.node)
	if n := puts(); n != 1 || !failed(1)() {
		t.Fatalf("while snap_big waits: %d PUTs, want 1; failures %+v", n, h.srv.eventsOf(proto.EvSnapshotFailed))
	}

	// Another sandbox's layer fits and is stored at once.
	snap("bx_small", "snap_small")
	waitFor(t, "snap_small stored", stored("snap_small"))
	tr := h.node.Status().UploadTrouble
	if tr == nil || tr.Layers != 1 || !strings.Contains(tr.Error, "server blob store is full") || !tr.RetryAt.After(time.Now()) {
		t.Fatalf("status does not say why snap_big waits: %+v", tr)
	}

	// The server has room again. A save is tried now, with what it builds on.
	setNoRoom(nil)
	snap("bx_big", "snap_save")
	waitFor(t, "snap_save stored", stored("snap_save"))
	if !stored("snap_big")() || !stored(periodic.ID)() {
		t.Fatal("snap_save stored without the layers below it")
	}
	if tr := h.node.Status().UploadTrouble; tr != nil {
		t.Fatalf("upload trouble stays after a success: %+v", tr)
	}

	// Once the wait is over, the server's next request is followed. A layer
	// erased from the node is no trouble any more.
	setNoRoom(map[string]bool{"snap_late": true})
	snap("bx_small", "snap_late")
	waitFor(t, "snap_late failed", failed(2))
	h.node.mu.Lock()
	f := h.node.uploadErr["snap_late"]
	f.RetryAt = time.Now().Add(-time.Second)
	h.node.uploadErr["snap_late"] = f
	h.node.mu.Unlock()
	ask("snap_late")
	waitFor(t, "snap_late tried again", failed(3))
	call(t, h.sess, "DELETE", "/v1/snapshots/snap_late", nil)
	if tr := h.node.Status().UploadTrouble; tr != nil {
		t.Fatalf("upload trouble of an erased layer: %+v", tr)
	}
}

// waitQuiet waits until no snapshot uploads.
func waitQuiet(t *testing.T, n *Node) {
	t.Helper()
	waitFor(t, "no uploads in flight", func() bool { return len(n.LocalSnapshots(true)) == 0 })
}

// #20: a full node says why no new sandbox fits (its capacity silently
// became what running sandboxes already had).
func TestDiskFullSaysWhy(t *testing.T) {
	h := start(t, func(c *Config) { c.DiskGiB = 1 })
	if d := h.node.Disk(); !strings.Contains(d.Full, "of the 1 GiB it may use") {
		t.Fatalf("budget: %+v", d)
	}
	huge := 1 << 30
	h.node.cfgMu.Lock()
	h.node.cfg.DiskGiB = 200
	h.node.cfg.DiskReserveGiB = &huge
	h.node.cfgMu.Unlock()
	h.node.diskMu.Lock()
	h.node.diskAt = time.Time{}
	h.node.diskMu.Unlock()
	if d := h.node.Disk(); !strings.Contains(d.Full, "1073741824 GiB of it stay free") {
		t.Fatalf("reserve: %+v", d)
	}
	h.srv.putImage("img1", []byte("base"))
	resp, body := call(t, h.sess, "POST", "/v1/vms", spec("bx_nofit"))
	if resp.StatusCode != 503 || !strings.Contains(string(body), "not enough free disk: the drive has") {
		t.Fatalf("create on a full node: %d %s", resp.StatusCode, body)
	}
}
