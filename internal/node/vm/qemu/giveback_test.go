//go:build linux

package qemu

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/crowdvm/crowdvm/internal/node/bench"
	"github.com/crowdvm/crowdvm/internal/node/vm"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// likeWindows makes this node punch holes as one on Windows does.
func likeWindows(t *testing.T) {
	punchHoles = func(f *os.File, holes []extent) error {
		for _, e := range holes {
			if err := syscall.Fallocate(int(f.Fd()), 3, e.off, e.len); err != nil { // PUNCH_HOLE | KEEP_SIZE
				return err
			}
		}
		return nil
	}
	t.Cleanup(func() { punchHoles = nil })
}

func allocated(t *testing.T, p string) int64 {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return bench.Allocated(p, fi)
}

// What the guest deleted leaves the drive when its layer is finished, what it
// kept stays as it was. The file layer ignores discards here, as on Windows.
func TestGiveBack(t *testing.T) {
	needQemuIO(t)
	likeWindows(t)
	d, err := New(Options{DataDir: t.TempDir(), Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	p := d.store.abs("disks/sb1-s1.qcow2")
	io := func(cmds ...string) {
		t.Helper()
		a := []string{"--image-opts", "driver=qcow2,discard=unmap,file.driver=file,file.filename=" + p + ",file.discard=ignore"}
		for _, c := range cmds {
			a = append(a, "-c", c)
		}
		if out, err := exec.Command("qemu-io", a...).CombinedOutput(); err != nil || strings.Contains(string(out), "failed") {
			t.Fatalf("qemu-io %v: %v\n%s", cmds, err, out)
		}
	}
	qimg(t, "create", "-q", "-f", "qcow2", p, "50G")
	// What is kept lies before, between and behind what is deleted.
	io("write -q -P 1 0 10M", "write -q -P 2 10M 70M", "write -q -P 3 30G 10M", "write -q -P 4 40G 70M", "write -q -P 5 45G 5M",
		"discard -q 10M 70M", "discard -q 40G 70M")
	whole := filepath.Join(t.TempDir(), "whole.qcow2")
	copyFile(t, p, whole)
	before := allocated(t, p)
	if before < 160<<20 {
		t.Fatalf("the file gave space back by itself (%d MiB): this test shows nothing", before>>20)
	}
	if _, err := d.addLayer("sb1", "s1", "disks/sb1-s1.qcow2", "", "", 0, nil, true); err != nil {
		t.Fatal(err)
	}
	if after := allocated(t, p); after > 27<<20 {
		t.Fatalf("%d of %d MiB are still on the drive", after>>20, before>>20)
	}
	if fileSize(p) != fileSize(whole) {
		t.Errorf("the file has %d bytes, before %d", fileSize(p), fileSize(whole))
	}
	qimg(t, "check", "-q", p)
	qimg(t, "compare", "-q", whole, p)

	// Refcounts that may be wrong are not trusted.
	f, err := os.OpenFile(whole, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.WriteAt([]byte{1}, 79) // incompatible feature: dirty
	before = allocated(t, whole)
	if err := giveBack(whole); err == nil || allocated(t, whole) != before {
		t.Fatalf("trusted the refcounts of a dirty file: %v", err)
	}
}

// Real VMs whose QEMU cannot make holes, as on Windows: the layers of a live
// save, of a merge and of a stop shrink, and the guest reads the same.
func TestE2EGiveBack(t *testing.T) {
	if os.Getenv("CROWDVM_E2E") != "1" || defaultAccel() != "kvm" {
		t.Skip("set CROWDVM_E2E=1 to boot real VMs (needs /dev/kvm)")
	}
	needQemuIO(t)
	bin, _ := buildGuest(t)
	base := testImage(t)
	root := os.Getenv("CROWDVM_E2E_DIR")
	if root == "" {
		root = devDir(t)
	}
	dir := filepath.Join(root, fmt.Sprintf("giveback-%d", time.Now().UnixNano()))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	src, lib := filepath.Join(dir, "nohole.c"), filepath.Join(dir, "nohole.so")
	os.WriteFile(src, []byte(`#include <errno.h>
int fallocate(int f, int m, long o, long n) { errno = EOPNOTSUPP; return -1; }
int fallocate64(int f, int m, long o, long n) { errno = EOPNOTSUPP; return -1; }
`), 0o644)
	if out, err := exec.Command("cc", "-shared", "-fPIC", "-o", lib, src).CombinedOutput(); err != nil {
		t.Fatalf("cc: %v %s", err, out)
	}
	t.Setenv("LD_PRELOAD", lib) // QEMU and qemu-img inherit it
	likeWindows(t)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	sshPub, _ := ssh.NewPublicKey(pub)
	e := &e2e{t: t, signer: signer, pub: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))}
	e.opt = Options{DataDir: dir, GuestBinary: bin, BootTimeout: 2 * time.Minute, Logf: t.Logf}
	var err error
	if e.d, err = New(e.opt); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, s := range e.d.List() {
			e.d.Destroy(context.Background(), s.SandboxID)
		}
		e.d.Close()
		os.RemoveAll(dir)
	})
	imp := filepath.Join(dir, "import.qcow2")
	copyFile(t, base, imp)
	if err := e.d.Store().ImportImage("test-img", imp); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Each round keeps 40 MiB and deletes 300 MiB written in between.
	sums := ""
	round := func(n int) {
		t.Helper()
		sums = e.sh("a", fmt.Sprintf(`set -e; f() { dd if=/dev/urandom of=$1 bs=1M count=$2 oflag=direct status=none; }
f keep%d.1 20; f junk 300; f keep%[1]d.2 20; sync; rm junk; sync; sudo fstrim /; sha256sum keep* | sha256sum`, n))
	}
	same := func(when string) {
		t.Helper()
		if got := e.sh("a", `sync; echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null; sha256sum keep* | sha256sum`); got != sums {
			t.Fatalf("%s: the guest reads other data: %s, want %s", when, got, sums)
		}
	}
	// saved checks a finished layer.
	saved := func(what string, ref proto.SnapshotRef, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		p, _ := e.d.Store().SnapshotPath(ref.ID)
		size, left := fileSize(p), allocated(t, p)
		t.Logf("%s: layer %s of %d MiB takes %d MiB (merged %v)", what, ref.ID, size>>20, left>>20, ref.Supersedes)
		if size-left < 200<<20 {
			t.Errorf("%s: only %d MiB given back", what, (size-left)>>20)
		}
		was := sum(t, p)
		// The guest works on; the layer stays the same file, byte for byte.
		if st, _ := e.d.Status("a"); st.State == proto.VMRunning {
			same(what)
			e.sh("a", "dd if=/dev/urandom of=later bs=1M count=50 oflag=direct status=none; sync; rm later; sudo fstrim /")
		}
		if sum(t, p) != was {
			t.Errorf("%s: the layer changed after it was recorded", what)
		}
		// -U: QEMU has the file open.
		qimg(t, "check", "-q", "-U", p)
	}

	e.start(e.spec("a", "", proto.BootCreate))
	round(0)
	f := punchHoles
	punchHoles = nil
	s0, err := e.d.Snapshot(vm.AsPeriodic(ctx), "a", "s0")
	punchHoles = f
	if err != nil {
		t.Fatal(err)
	}
	p, _ := e.d.Store().SnapshotPath(s0.ID)
	if size, left := fileSize(p), allocated(t, p); size-left > 100<<20 {
		t.Fatalf("QEMU gave %d MiB back itself: this test shows nothing", (size-left)>>20)
	}
	for n := 1; n <= 2; n++ {
		round(n)
		ref, err := e.d.Snapshot(vm.AsPeriodic(ctx), "a", fmt.Sprint("s", n))
		saved("live save", ref, err)
	}
	round(3)
	merged, err := e.d.Snapshot(vm.AsPeriodic(ctx), "a", "s3")
	if len(merged.Supersedes) != 3 {
		t.Fatalf("no merge: %+v %v", merged, err)
	}
	saved("live save with a merge", merged, err)
	round(4)
	last, err := e.d.Stop(ctx, "a", "s4", false)
	saved("stop", last, err)
	e.start(e.spec("a", "s4", proto.BootResume))
	same("resume")
	round(5)
	ref, err := e.d.Snapshot(ctx, "a", "s5")
	saved("live save after the resume", ref, err)
}
