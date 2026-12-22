package node

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// The tests' data dirs are in the temp dir, whose free space must not decide
// how many sandboxes a test may start.
func init() { dataDirFree = func(string) (uint64, error) { return 1 << 40, nil } }

// fakeDrive replaces what the node measures (GiB); set changes it for n.
func fakeDrive(t *testing.T, usedGiB, freeGiB int64) (set func(n *Node, usedGiB, freeGiB int64)) {
	var used, free atomic.Int64
	used.Store(usedGiB << 30)
	free.Store(freeGiB << 30)
	oldSize, oldFree := dirSize, dataDirFree
	dirSize = func(string) int64 { return used.Load() }
	dataDirFree = func(string) (uint64, error) { return uint64(free.Load()), nil }
	t.Cleanup(func() { dirSize, dataDirFree = oldSize, oldFree })
	return func(n *Node, u, f int64) {
		used.Store(u << 30)
		free.Store(f << 30)
		n.diskMu.Lock()
		n.diskAt = time.Time{}
		n.diskMu.Unlock()
	}
}

func diskTestNode(t *testing.T) *Node {
	t.Helper()
	cfg, err := LoadConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.CPUs, cfg.MemoryMiB, cfg.DiskGiB, cfg.MaxSandboxes = 8, 16384, 200, 3
	cfg.Paused = true // CreateVM stops at the capacity check
	return New(cfg, newFakeDriver(t, newFakeGuest(t)), slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// The limit is real space, follows the drive, and never promises more than
// the drive can give.
func TestDiskLimit(t *testing.T) {
	gib := func(n int) *int { return &n }
	for _, c := range []struct {
		name           string
		used, free     int64
		disk           int
		reserve        *int
		limit, sandbox int // GiB; what sandbox sizes may add up to
		full           string
	}{
		{"big drive, set limit and reserve", 268, 1443, 1000, gib(200), 1000, 2928, ""},
		{"set limit below half", 14, 135, 60, gib(50), 60, 184, ""},
		{"auto", 41, 89, 0, nil, 65, 96, ""},
		{"auto, larger", 58, 194, 0, nil, 126, 272, ""},
		{"auto, small drive", 4, 36, 0, nil, 20, 64, ""},
		{"owner adds 60 GiB of files", 41, 29, 0, nil, 35, 0, "uses 41.0 of the 35 GiB it may use"},
		{"set limit, drive filled by its owner", 268, 230, 1000, gib(200), 298, 120, ""},
		{"set limit, drive full", 268, 100, 1000, gib(200), 268, 0, "has 100.0 GiB free and 200 GiB of it stay free"},
		{"limit lowered below use", 268, 1443, 100, nil, 100, 0, "uses 268.0 of the 100 GiB"},
	} {
		fakeDrive(t, c.used, c.free)
		n := diskTestNode(t)
		n.cfg.DiskGiB, n.cfg.DiskReserveGiB = c.disk, c.reserve
		cp, ds := n.capacity()
		if cp.DiskGiB < 1000 {
			t.Errorf("%s: %d GiB: an older server would call a large sandbox impossible", c.name, cp.DiskGiB)
		}
		sizes := ds.leftGiB() * proto.DiskSizesPerGiB
		if int(ds.LimitBytes>>30) != c.limit || sizes != c.sandbox || (ds.Full == "") != (c.full == "") || !strings.Contains(ds.Full, c.full) {
			t.Errorf("%s: limit %d, sandbox sizes %d, full %q; want %d, %d, %q", c.name, ds.LimitBytes>>30, sizes, ds.Full, c.limit, c.sandbox, c.full)
		}
		if u := n.heartbeatPayload(false).Usage; u.DiskUsedGiB != int(c.used) || u.DiskLimitGiB != c.limit || u.DiskFreeGiB != int(c.free) {
			t.Errorf("%s: reported %+v", c.name, u)
		}
	}
}

// Fewer sandboxes start as the running ones grow, and none is stopped when
// they pass the limit.
func TestSandboxesGrowIntoTheLimit(t *testing.T) {
	set := fakeDrive(t, 5, 145)
	h := start(t, func(c *Config) { c.DiskGiB, c.CPUs, c.MaxSandboxes = 60, 32, 20 })
	h.srv.putImage("img1", []byte("base"))
	started := 0
	create := func() bool {
		resp, body := call(t, h.sess, "POST", "/v1/vms", spec(fmt.Sprintf("bx_%d", started+1)))
		if resp.StatusCode == 202 {
			started++
			h.waitState(t, fmt.Sprintf("bx_%d", started), proto.VMRunning)
		} else if !strings.Contains(string(body), "disk") {
			t.Fatalf("refused for another reason: %s", body)
		}
		return resp.StatusCode == 202
	}
	for create() {
	}
	if started != 4 { // 4 x 51 <= 4 x (60-5) < 5 x 51
		t.Fatalf("%d sandboxes started with 55 GiB left", started)
	}
	set(h.node, 90, 60) // all of them grew, past the limit
	if create() || h.node.Usage().VMs != 4 {
		t.Fatal("over the limit: nothing new starts, everything keeps running")
	}
	if d := h.node.Disk().String(); d != "90 of 60 GiB used, 60 GiB free on the drive" {
		t.Fatal(d)
	}
}

func TestDiskSetting(t *testing.T) {
	var c Config
	for _, s := range [][2]string{{"200G", "200GiB"}, {"auto", "auto"}, {"1T", "1024GiB"}, {"", "auto"}} {
		if err := c.Set("disk", s[0]); err != nil {
			t.Fatal(err)
		}
		if v, _ := c.Get("disk"); v != s[1] {
			t.Errorf("disk %q reads back as %q, want %q", s[0], v, s[1])
		}
	}
	if err := c.Set("disk-overcommit", "4"); err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Error(err)
	}
}

// Space a guest's trim gives back is a hole in its disk file: it must return
// to the limit.
func TestUsedSpaceIsAllocatedSpace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Truncate makes no hole on NTFS")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "disk.qcow2")
	if err := os.WriteFile(p, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(p, 1<<30); err != nil {
		t.Fatal(err)
	}
	if n := dirSize(dir); n < 1<<20 || n > 2<<20 {
		t.Fatalf("counted %d bytes, want about 1 MiB", n)
	}
}

// A data dir may be a link to a larger drive.
func TestUsedSpaceBehindALink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "node")
	if err := os.Symlink(dir, link); err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "disk.qcow2"), make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := dirSize(link); n < 1<<20 {
		t.Fatalf("counted %d bytes behind the link", n)
	}
}
