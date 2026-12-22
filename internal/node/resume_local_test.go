package node

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// A stopped sandbox resumes on the node that holds its layers although they
// used up the owner's disk budget; the owner's free-space reserve holds.
func TestResumeOverBudget(t *testing.T) {
	var used, free atomic.Int64
	used.Store(10 << 30)
	free.Store(200 << 30)
	oldSize, oldFree := dirSize, dataDirFree
	dirSize = func(string) int64 { return used.Load() }
	dataDirFree = func(string) (uint64, error) { return uint64(free.Load()), nil }
	t.Cleanup(func() { dirSize, dataDirFree = oldSize, oldFree }) // after the node stopped
	reserve := 50
	h := start(t, func(c *Config) { c.DiskGiB, c.DiskReserveGiB, c.CPUs, c.MaxSandboxes = 60, &reserve, 16, 8 })
	h.srv.putImage("img1", []byte("base"))
	setDisk := func(u, f int64) {
		used.Store(u << 30)
		free.Store(f << 30)
		h.node.diskMu.Lock()
		h.node.diskAt = time.Time{}
		h.node.diskMu.Unlock()
	}
	post := func(sp proto.VMSpec) (int, string) {
		resp, body := call(t, h.sess, "POST", "/v1/vms", sp)
		return resp.StatusCode, string(body)
	}

	if code, body := post(spec("bx_1")); code != http.StatusAccepted {
		t.Fatalf("create: %d %s", code, body)
	}
	h.waitState(t, "bx_1", proto.VMRunning)
	if resp, body := call(t, h.sess, "POST", "/v1/vms/bx_1/stop", proto.StopRequest{SnapshotID: "snap_1"}); resp.StatusCode != 200 {
		t.Fatalf("stop: %d %s", resp.StatusCode, body)
	}
	resume := spec("bx_1")
	resume.ParentID, resume.Guest.Boot = "snap_1", proto.BootResume

	setDisk(60, 150) // the layers fill the budget, the host has 100 GiB to spare
	if cp, _ := h.node.capacity(); cp.DiskGiB != 0 || cp.ResumeDiskGiB != 240 {
		t.Fatalf("over budget: %+v", cp)
	}
	fork, gone := resume, resume
	fork.SandboxID, fork.Guest.Boot = "bx_2", proto.BootFork
	gone.SandboxID, gone.ParentID = "bx_3", "snap_elsewhere"
	for name, sp := range map[string]proto.VMSpec{"new sandbox": spec("bx_4"), "fork": fork, "resume without its layers": gone} {
		if code, body := post(sp); code != 503 || !strings.Contains(body, "of its 60 GiB budget") {
			t.Errorf("%s over budget: %d %s", name, code, body)
		}
	}

	setDisk(60, 51) // 1 GiB above the reserve
	if cp, _ := h.node.capacity(); cp.ResumeDiskGiB != 0 {
		t.Fatalf("host nearly full: %+v", cp)
	}
	if code, body := post(resume); code != 503 || !strings.Contains(body, "not enough free disk") {
		t.Fatalf("resume into the reserve: %d %s", code, body)
	}

	setDisk(60, 150)
	if code, body := post(resume); code != http.StatusAccepted {
		t.Fatalf("resume over budget: %d %s", code, body)
	}
	waitFor(t, "bx_1 started again", func() bool {
		h.drv.mu.Lock()
		defer h.drv.mu.Unlock()
		return len(h.drv.starts) == 2
	})
}
