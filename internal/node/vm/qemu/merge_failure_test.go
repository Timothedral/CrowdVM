package qemu

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// mergeFixture is a VM "sb1" whose chain (image, s1, s2, s3, overlay) is due
// for a merge, each file with its own pattern.
func mergeFixture(t *testing.T) (*Driver, *machine) {
	t.Helper()
	needQemuIO(t)
	d, err := New(Options{DataDir: t.TempDir(), Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	img := filepath.Join(t.TempDir(), "img.qcow2")
	qimg(t, "create", "-q", "-f", "qcow2", img, "64M")
	qio(t, img, "write -P 0x11 0 1M")
	if err := d.store.ImportImage("img1", img); err != nil {
		t.Fatal(err)
	}
	parent, parentID := d.store.abs("disks/image-img1.qcow2"), ""
	for i, id := range []string{"s1", "s2", "s3", "ov"} {
		rel := "disks/sb1-" + id + ".qcow2"
		qimg(t, "create", "-q", "-f", "qcow2", "-b", parent, "-F", "qcow2", d.store.abs(rel), "64M")
		qio(t, d.store.abs(rel), "write -P "+[]string{"0x22", "0x33", "0x44", "0x55"}[i]+" "+[]string{"4M", "8M", "12M", "16M"}[i]+" 2M")
		if id != "ov" {
			if _, err := d.addLayer("sb1", id, rel, parentID, "img1", 0, nil, true); err != nil {
				t.Fatal(err)
			}
			parentID = id
		}
		parent = d.store.abs(rel)
	}
	m := &machine{id: "sb1", snapWr: -1, rec: vmRecord{Spec: proto.VMSpec{SandboxID: "sb1", ImageID: "img1"},
		ImageID: "img1", Disk: "disks/sb1-ov.qcow2", Parent: "s3"}, st: proto.VMStatus{SandboxID: "sb1", State: proto.VMRunning}}
	d.vms["sb1"] = m
	return d, m
}

// checkPatterns reads every layer's pattern through the file p.
func checkPatterns(t *testing.T, p string) {
	t.Helper()
	for _, c := range []string{"read -P 0x11 0 1M", "read -P 0x22 4M 2M", "read -P 0x33 8M 2M", "read -P 0x44 12M 2M", "read -P 0x55 16M 2M"} {
		qio(t, p, c)
	}
}

// A block-stream that fails half way (EINVAL, as QEMU on Windows reports a
// full or failing disk) refused the snapshot, and with it the stop, every
// minute for hours. The snapshot now goes on top of the unmerged layers, the
// disk reads the same, and the merge is not tried again at once.
func TestSnapshotSurvivesFailedMerge(t *testing.T) {
	d, m := mergeFixture(t)
	sock := filepath.Join(t.TempDir(), "q.sock")
	// The write that fails is one of the copied data clusters: 4 writes
	// pass, then one fails as on a disk that is full for a moment.
	drive := "if=none,id=disk0,format=qcow2,file.driver=blkdebug,file.image.filename=" + d.store.abs(m.rec.Disk)
	for i, st := range []string{"1", "2", "3", "4"} {
		n := string(rune('0' + i))
		drive += ",file.set-state." + n + ".event=write_aio,file.set-state." + n + ".state=" + st + ",file.set-state." + n + ".new_state=" + string(rune('2'+i))
	}
	drive += ",file.inject-error.0.event=write_aio,file.inject-error.0.state=5,file.inject-error.0.errno=22,file.inject-error.0.once=on"
	cmd := exec.Command(d.qemu, "-nodefaults", "-display", "none", "-machine", "none", "-qmp", "unix:"+sock+",server=on,wait=off", "-drive", drive)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	defer func() { _ = cmd.Process.Kill(); <-exited }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var q *qmp
	var err error
	for q == nil {
		if q, err = dialQMP(ctx, "unix", sock); err != nil {
			select {
			case <-exited:
				t.Fatalf("qemu: %s", out.String())
			case <-ctx.Done():
				t.Fatal(err)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	m.run = &run{q: q, proc: cmd.Process, exited: exited}

	step, err := d.planMerge("", "s3", "img1")
	if err != nil || step.n != 3 {
		t.Fatalf("the fixture must be due for a merge: %+v %v", step, err)
	}
	ref, err := d.Snapshot(ctx, "sb1", "s4")
	if err != nil {
		t.Fatalf("a failed merge failed the snapshot: %v", err)
	}
	if ref.ParentID != "s3" || len(ref.Supersedes) != 0 {
		t.Fatalf("s4 must sit on the unmerged s3: %+v", ref)
	}
	if !d.store.HasSnapshot("s1") || !d.store.HasSnapshot("s3") {
		t.Fatal("layers the failed merge did not absorb were erased")
	}
	if !time.Now().Before(m.run.mergeAfter) {
		t.Fatal("no merge failed, or it would be tried again at once")
	}
	if err := q.cmd(ctx, "quit", nil, nil); err != nil && !errors.Is(err, errQMPClosed) {
		t.Fatal(err)
	}
	<-exited
	p4, _ := d.store.SnapshotPath("s4")
	checkPatterns(t, p4)

	// The stop merges offline: the disk is whole again, so this one works.
	ref, err = d.Stop(ctx, "sb1", "s5", true)
	if err != nil {
		t.Fatal(err)
	}
	if ref.ParentID != "" {
		t.Fatalf("the stop did not catch up on the merge: %+v", ref)
	}
	p5, _ := d.store.SnapshotPath("s5")
	checkPatterns(t, p5)
}

// A merge needs room for a second copy of its layers. Without it a stop
// keeps them instead of failing (and of filling the disk on the way).
func TestStopWithoutRoomToMerge(t *testing.T) {
	d, _ := mergeFixture(t)
	old := dataDirFree
	dataDirFree = func(string) (uint64, error) { return ioErrorFree + 1, nil }
	defer func() { dataDirFree = old }()
	ref, err := d.Stop(context.Background(), "sb1", "s4", true)
	if err != nil || ref.ParentID != "s3" || len(ref.Supersedes) != 0 {
		t.Fatalf("stop: %+v %v", ref, err)
	}
	p, _ := d.store.SnapshotPath("s4")
	checkPatterns(t, p)
}

// Sandboxes may fill the drive down to its reserve. Merging must still work
// there: it is what gives back the data they deleted after a save. A trimmed
// layer counts with the space it takes, not with its length.
func TestMergeAtTheReserve(t *testing.T) {
	d, _ := mergeFixture(t)
	d.SetKeepFree(func() int64 { return 10 << 30 })
	old := dataDirFree
	merging := int64(0)
	dataDirFree = func(string) (uint64, error) { merging = d.Merging(); return 10 << 30, nil }
	defer func() { dataDirFree = old }()
	if runtime.GOOS != "windows" { // Truncate makes no hole on NTFS
		p := d.store.abs("disks/sb1-s1.qcow2")
		if err := errors.Join(os.Chmod(p, 0o600), os.Truncate(p, 20<<30)); err != nil {
			t.Fatal(err)
		}
	}
	ref, err := d.Stop(context.Background(), "sb1", "s4", true)
	if err != nil || ref.ParentID != "" || len(ref.Supersedes) != 3 {
		t.Fatalf("not merged: %+v %v", ref, err)
	}
	if after := d.Merging(); merging < 6<<20 || after != 0 {
		t.Errorf("%d bytes known to merge while it did, %d after", merging, after)
	}
	p, _ := d.store.SnapshotPath("s4")
	checkPatterns(t, p)
}
