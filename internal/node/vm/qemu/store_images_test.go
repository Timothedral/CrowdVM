package qemu

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// Issue 26: the node's heartbeat lists the images, and s.mu is held across
// disk I/O (snapshot records, gc): listing must not wait for it.
func TestImagesDoNotWaitForTheStoreLock(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"img2", "img1"} {
		if err := os.WriteFile(filepath.Join(dir, "images", id+".json"), []byte(`{"id":"`+id+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := openStore(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock() // a disk write in progress
	defer s.mu.Unlock()
	got := make(chan []string, 1)
	go func() { got <- s.Images() }()
	select {
	case ids := <-got:
		if !slices.Equal(ids, []string{"img1", "img2"}) {
			t.Fatalf("images %v", ids)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Images waited for the store lock")
	}
}

// An image goes when the server does not need it and nothing here builds on it,
// also no deleted layer that something may still read through.
func TestSweepImages(t *testing.T) {
	d, err := New(Options{DataDir: t.TempDir(), Logf: t.Logf})
	if err != nil {
		t.Skip(err)
	}
	defer d.Close()
	s := d.store
	for _, id := range []string{"old", "of-vm", "of-layer", "of-deleted", "local"} {
		m := &imageMeta{ID: id, File: "disks/image-" + id + ".qcow2"}
		os.WriteFile(s.abs(m.File), []byte("x"), 0o444)
		if err := writeJSON(filepath.Join(s.dir, "images", id+".json"), m); err != nil {
			t.Fatal(err)
		}
		s.images[id] = m
	}
	s.snaps["a"] = &snapMeta{Ref: proto.SnapshotRef{ID: "a", ImageID: "of-layer"}}
	s.snaps["b"] = &snapMeta{Ref: proto.SnapshotRef{ID: "b", ImageID: "of-deleted"}, Deleted: true}
	d.vms["vm"] = &machine{id: "vm", rec: vmRecord{ImageID: "of-vm"}}
	defer delete(d.vms, "vm")
	unneeded := []string{"old", "of-vm", "of-layer", "of-deleted", "elsewhere"}

	d.vms["new"] = &machine{id: "new"} // being created: its image is not known yet
	if got := d.SweepImages(unneeded); got != nil {
		t.Fatalf("erased %v while a machine is being created", got)
	}
	delete(d.vms, "new")
	if got := d.SweepImages(unneeded); !slices.Equal(got, []string{"old"}) {
		t.Fatalf("erased %v, want old", got)
	}
	if got := s.Images(); !slices.Equal(got, []string{"local", "of-deleted", "of-layer", "of-vm"}) {
		t.Fatalf("images left: %v", got)
	}
	for _, f := range []string{"disks/image-old.qcow2", "images/old.json"} {
		if _, err := os.Stat(s.abs(f)); !os.IsNotExist(err) {
			t.Errorf("%s: %v", f, err)
		}
	}
}
