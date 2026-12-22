package qemu

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// Field report (#20): with the server unable to retire them, a node kept
// every periodic layer a merge superseded (714 of 1071 GiB stored). The
// node erases them itself now, but only periodic layers of the merging
// sandbox that nothing local builds on.
func TestRetireMergedKeepsWhatIsStillNeeded(t *testing.T) {
	s, err := openStore(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	add := func(id, parent, sandbox string, periodic bool) {
		t.Helper()
		rel := "disks/" + id + ".qcow2"
		if err := os.WriteFile(s.abs(rel), []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
		ref := proto.SnapshotRef{ID: id, ParentID: parent, ImageID: "img", SandboxID: sandbox}
		if err := s.addSnapshot(ref, rel, 1, 0, periodic); err != nil {
			t.Fatal(err)
		}
	}
	// bx_a: p <- l1 <- save <- l2 <- l3, then a fork's VM runs on f2 <- f1.
	add("p", "", "bx_a", true)
	add("l1", "p", "bx_a", true)
	add("save", "l1", "bx_a", false) // a saved snapshot's layer: the server may need its upload
	add("l2", "save", "bx_a", true)
	add("l3", "l2", "bx_a", true)
	add("f1", "p", "bx_a", true)
	add("f2", "f1", "bx_a", true)
	add("other", "p", "bx_b", true) // another sandbox's layer
	s.inUse = func() ([]string, []string) { return []string{"f2"}, nil }
	// m merged everything above p (block-stream copied their data into it).
	add("m", "p", "bx_a", true)
	s.retireMerged(proto.SnapshotRef{ID: "m", SandboxID: "bx_a", Supersedes: []string{"l3", "l2", "save", "l1", "f2", "f1", "other", "m", "gone"}})

	for id, want := range map[string]bool{
		"l3": false, "l2": false, // merged away, nothing builds on them
		"save": true, "l1": true, // not periodic, and what it builds on
		"f2": true, "f1": true, // a VM runs on them
		"other": true, // not bx_a's
		"m":     true, "p": true,
	} {
		_, err := os.Stat(s.abs("disks/" + id + ".qcow2"))
		if got := err == nil; got != want {
			t.Errorf("%s on disk = %v, want %v", id, got, want)
		}
		if got := s.HasSnapshot(id); got != want {
			t.Errorf("HasSnapshot(%s) = %v, want %v", id, got, want)
		}
	}
	// The erasure is recorded: a restart does not bring them back.
	s, err = openStore(s.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if s.snaps["l3"] != nil || s.snaps["save"] == nil || !s.snaps["m"].Periodic {
		t.Fatalf("records after restart: l3 %v, save %v, m %+v", s.snaps["l3"], s.snaps["save"], s.snaps["m"])
	}
}

// A lazily booted VM reads the top of its chain from URLs. Those layers have
// no local record, and the local ones below them are in use all the same.
func TestRetireMergedKeepsLazyChain(t *testing.T) {
	d, err := New(Options{DataDir: t.TempDir()})
	if err != nil {
		t.Skip(err) // no qemu here
	}
	defer d.Close()
	for _, id := range []string{"p", "q"} { // two periodic layers of bx_a
		rel := "disks/" + id + ".qcow2"
		if err := os.WriteFile(d.store.abs(rel), []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := d.store.addSnapshot(proto.SnapshotRef{ID: id, ImageID: "img", SandboxID: "bx_a"}, rel, 1, 0, true); err != nil {
			t.Fatal(err)
		}
	}
	d.vms["bx_b"] = &machine{id: "bx_b", rec: vmRecord{Parent: "x", Lazy: []lazyLayer{{ID: "x", URL: "http://node/x"}, {ID: "p"}}}}
	d.store.retireMerged(proto.SnapshotRef{ID: "m", SandboxID: "bx_a", Supersedes: []string{"q", "p"}})
	if !d.store.HasSnapshot("p") {
		t.Error("erased a layer a lazily booted VM reads")
	}
	if d.store.HasSnapshot("q") {
		t.Error("kept a merged-away layer nothing uses")
	}
	delete(d.vms, "bx_b") // has no process to close
}

// A stop merges periodic layers into the stopped overlay (offline rebase):
// their data moves into the stop layer and their files go at once.
func TestFreezeErasesMergedPeriodicLayers(t *testing.T) {
	needQemuIO(t)
	dir, src := t.TempDir(), t.TempDir()
	img := filepath.Join(src, "base.qcow2")
	qimg(t, "create", "-q", "-f", "qcow2", img, "64M")
	d, err := New(Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.Store().ImportImage("img", img); err != nil {
		t.Fatal(err)
	}
	back, _ := d.Store().ImagePath("img")
	parent := ""
	for i, lvl := range []int{1, 0, 0, 0} { // s0 (level 1) <- s1 <- s2 <- s3, all periodic
		id := fmt.Sprintf("s%d", i)
		rel := "disks/" + id + ".qcow2"
		qimg(t, "create", "-q", "-f", "qcow2", "-b", back, "-F", "qcow2", d.store.abs(rel), "64M")
		qio(t, d.store.abs(rel), fmt.Sprintf("write -P 0x%d1 %dM 64k", i+1, i))
		if _, err := d.addLayer("bx_t", id, rel, parent, "img", lvl, nil, true); err != nil {
			t.Fatal(err)
		}
		back, parent = d.store.abs(rel), id
	}
	ov := "disks/vm.qcow2"
	qimg(t, "create", "-q", "-f", "qcow2", "-b", back, "-F", "qcow2", d.store.abs(ov), "64M")
	m := &machine{id: "bx_t", rec: vmRecord{ImageID: "img", Disk: ov, Parent: "s3"}}
	d.vms[m.id] = m
	os.MkdirAll(d.vmDir(m.id), 0o700)
	ref, err := d.freeze(m, "s4")
	if err != nil || ref.ParentID != "s0" || len(ref.Supersedes) != 3 {
		t.Fatalf("freeze %+v %v", ref, err)
	}
	for _, id := range []string{"s1", "s2", "s3"} {
		if d.Store().HasSnapshot(id) {
			t.Errorf("merged-away %s still in the store", id)
		}
		if _, err := os.Stat(d.store.abs("disks/" + id + ".qcow2")); !os.IsNotExist(err) {
			t.Errorf("merged-away %s still on disk: %v", id, err)
		}
	}
	p, _ := d.Store().SnapshotPath("s4")
	for i := range 4 {
		qio(t, p, fmt.Sprintf("read -P 0x%d1 %dM 64k", i+1, i))
	}
}
