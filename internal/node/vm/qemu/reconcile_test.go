package qemu

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/vm"
)

// The node stops while a live snapshot merges layers, at each point between
// qemu's switch to the new overlay and the save of vm.json. The next node
// process must know the frozen layer by a snapshot id: on a hidden one
// (_layer-...) the server refuses every later periodic snapshot, silently.
func TestReconcileInterruptedSnapshot(t *testing.T) {
	needQemuIO(t)
	// s0 (level 1) <- s1 <- s2 <- s3 <- a VM in a real qemu; s4 merges s3..s1.
	setup := func(t *testing.T, logf func(string, ...any)) (*Driver, *machine) {
		dir, src := t.TempDir(), t.TempDir()
		img := filepath.Join(src, "base.qcow2")
		qimg(t, "create", "-q", "-f", "qcow2", img, "64M")
		d, err := New(Options{DataDir: dir, Logf: logf})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		if err := d.Store().ImportImage("img", img); err != nil {
			t.Fatal(err)
		}
		back, _ := d.Store().ImagePath("img")
		overlay := func(rel string) {
			qimg(t, "create", "-q", "-f", "qcow2", "-b", back, "-F", "qcow2", d.store.abs(rel), "64M")
		}
		parent := ""
		for i, lvl := range []int{1, 0, 0, 0} {
			id := fmt.Sprintf("s%d", i)
			rel := "disks/" + id + ".qcow2"
			overlay(rel)
			qio(t, d.store.abs(rel), fmt.Sprintf("write -P 0x%d1 %dM 64k", i+1, i))
			if _, err := d.addLayer("bx_t", id, rel, parent, "img", lvl, nil, true); err != nil {
				t.Fatal(err)
			}
			back, parent = d.store.abs(rel), id
		}
		m := &machine{id: "bx_t", rec: vmRecord{ImageID: "img", Disk: "disks/bx_t-0.qcow2", Parent: "s3"}}
		overlay(m.rec.Disk)
		os.MkdirAll(d.vmDir(m.id), 0o700)
		sock := filepath.Join(src, "q")
		cmd := exec.Command("qemu-system-x86_64", "-machine", "none", "-nodefaults", "-display", "none", "-S",
			"-drive", "file="+d.store.abs(m.rec.Disk)+",if=none,id=disk0,format=qcow2", "-qmp", "unix:"+sock+",server=on,wait=off")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		q, err := dialQMP(ctx, "unix", sock)
		for ; err != nil && ctx.Err() == nil; q, err = dialQMP(ctx, "unix", sock) {
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			t.Fatal(err)
		}
		m.run = &run{q: q, exited: make(chan struct{})}
		d.vms[m.id] = m
		return d, m
	}
	ctx := vm.AsPeriodic(context.Background())

	t.Run("erase last", func(t *testing.T) {
		var d *Driver
		var saved string // vm.json when the merged layers go
		d, m := setup(t, func(f string, a ...any) {
			if strings.Contains(f, "erasing") {
				b, _ := os.ReadFile(filepath.Join(d.vmDir("bx_t"), "vm.json"))
				saved = string(b)
			}
		})
		if _, err := d.Snapshot(ctx, m.id, "s4"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(saved, `"s4"`) || d.store.HasSnapshot("s3") {
			t.Fatalf("s3 kept %v; vm.json when it was erased: %q", d.store.HasSnapshot("s3"), saved)
		}
	})

	for name, c := range map[string]struct {
		crash func(d *Driver, m *machine)
		want  string // the parent after the restart ("" = a new snapshot id)
		lazy  bool
	}{ // short names: a socket path has at most 108 bytes
		"recorded":     {want: "s4"},
		"not recorded": {crash: func(d *Driver, m *machine) { delete(d.store.snaps, "s4") }},
		"lazy boot":    {want: "s4", lazy: true},
		"deleted": {want: "s4", crash: func(d *Driver, m *machine) {
			d.store.snaps["s4"].Deleted = true
		}},
		// An older node hid it and did not save vm.json: gc must not erase the file.
		"hidden": {want: "_layer-1", crash: func(d *Driver, m *machine) {
			l := *d.store.snaps["s4"]
			l.Ref.ID, l.Deleted = "_layer-1", true
			d.store.snaps["_layer-1"] = &l
		}},
	} {
		t.Run(name, func(t *testing.T) {
			d, m := setup(t, t.Logf)
			if _, err := d.Snapshot(ctx, m.id, "s4"); err != nil {
				t.Fatal(err)
			}
			disk := m.rec.Disk
			// What the next process finds: vm.json from after the merge.
			m.rec.Disk, m.rec.Parent = "disks/bx_t-0.qcow2", "s0"
			if c.lazy {
				m.rec.Lazy = []lazyLayer{{ID: "s0", URL: "http://node/s0"}}
			}
			if c.crash != nil {
				c.crash(d, m)
			}
			d.reconcileDisk(m, m.run.q)
			parent := m.rec.Parent
			if m.rec.Disk != disk || (c.want != "" && parent != c.want) {
				t.Fatalf("reconciled to %s on %s, want %s on %q", m.rec.Disk, parent, disk, c.want)
			}
			if b, _ := os.ReadFile(filepath.Join(d.vmDir(m.id), "vm.json")); !strings.Contains(string(b), `"`+parent+`"`) {
				t.Errorf("vm.json not saved: %s", b)
			}
			if c.lazy { // a relaunch builds the disk from these
				if len(m.rec.LazyTop) != 1 || m.rec.LazyTop[0] != (lazyLayer{ID: "s4", File: "disks/bx_t-0.qcow2"}) {
					t.Fatalf("LazyTop %+v", m.rec.LazyTop)
				}
				return
			}
			// GC keeps the layer, and later snapshots name a known parent.
			d.store.gc()
			ref, err := d.Snapshot(ctx, m.id, "s5")
			if err != nil || ref.ParentID != parent {
				t.Fatalf("next snapshot %+v %v, want parent %s", ref, err, parent)
			}
			if c.want == "" {
				if p, ok := d.store.SnapshotRef(parent); !ok || !strings.HasPrefix(parent, "snap_") || p.ParentID != "s0" || p.SandboxID != m.id || p.ImageID != "img" {
					t.Errorf("recorded layer %+v %v", p, ok)
				}
			}
			p, _ := d.store.SnapshotPath("s5")
			for i := range 4 {
				qio(t, p, fmt.Sprintf("read -P 0x%d1 %dM 64k", i+1, i))
			}
		})
	}
}
