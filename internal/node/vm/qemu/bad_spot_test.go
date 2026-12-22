package qemu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/vm"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// writerBoot is a boot sector that writes itself to sector 2048 of its disk
// (BIOS int 13h, ah=43h) and then halts.
var writerBoot = []byte{
	0x31, 0xc0, 0x8e, 0xd8, 0x8e, 0xc0, // ax = ds = es = 0
	0xbe, 0x14, 0x7c, // si = the packet below
	0xb8, 0x00, 0x43, 0xb2, 0x80, 0xcd, 0x13, // write
	0xfb, 0xf4, 0xeb, 0xfd, // sti; hlt; loop
	0x10, 0, 1, 0, 0x00, 0x7c, 0, 0, 0x00, 0x08, 0, 0, 0, 0, 0, 0, // 1 sector from 0:7c00 to LBA 2048
}

// A disk file with one spot that refuses writes (an I/O error), under the -drive options of Windows: the VM pauses, is named as sitting on a
// bad drive after some repeats, and a snapshot (what Node.onDriverStatus takes
// then) gives it a new file, where the same write arrives.
func TestNewFileCuresABadSpot(t *testing.T) {
	needQemuIO(t)
	poll, least, arg := diskPoll, ioErrorFree, werrorArg
	diskPoll, ioErrorFree, werrorArg = 20*time.Millisecond, 0, werror("windows")
	d, err := New(Options{DataDir: t.TempDir(), Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	boot := make([]byte, 512)
	copy(boot, writerBoot)
	boot[510], boot[511] = 0x55, 0xaa
	dir := t.TempDir()
	raw, disk, conf := filepath.Join(dir, "boot.img"), filepath.Join(d.opt.DataDir, "disks", "sb.qcow2"), filepath.Join(dir, "blkdebug.conf")
	img := append(boot, make([]byte, 8<<20-512)...)
	copy(img[1<<20:], bytes.Repeat([]byte{0x42}, 64<<10)) // so sector 2048 has its place in the file
	if err := os.WriteFile(raw, img, 0o644); err != nil {
		t.Fatal(err)
	}
	qimg(t, "convert", "-O", "qcow2", raw, disk)
	var ext []struct{ Start, Length, Offset int64 }
	if js, err := exec.Command("qemu-img", "map", "--output=json", disk).Output(); err != nil || json.Unmarshal(js, &ext) != nil {
		t.Fatalf("map: %v %s", err, js)
	}
	spot := int64(-1)
	for _, x := range ext {
		if x.Offset > 0 && x.Start <= 1<<20 && 1<<20 < x.Start+x.Length {
			spot = (x.Offset + 1<<20 - x.Start) / 512
		}
	}
	if err := os.WriteFile(conf, fmt.Appendf(nil, "[inject-error]\nevent = \"write_aio\"\nerrno = \"5\"\nonce = \"off\"\nsector = \"%d\"\n", spot), 0o644); err != nil {
		t.Fatal(err)
	}
	// The driver's own disk options, with the bad spot below them.
	rec := vmRecord{Spec: proto.VMSpec{SandboxID: "sb", Size: proto.Size{VCPU: 1, MemoryMiB: 512}}, Disk: "disks/sb.qcow2"}
	args := mustArgs(t, d, rec, dir, 4242, "", "q")
	sock := filepath.Join(dir, "q.sock")
	qargs := []string{"-nodefaults", "-display", "none", "-m", "32", "-accel", "tcg", "-qmp", "unix:" + sock + ",server=on,wait=off"}
	for i, a := range args {
		if a == "-drive" && strings.Contains(args[i+1], "id=disk0") {
			qargs = append(qargs, "-drive", strings.Replace(args[i+1], "file=", "file=blkdebug:"+conf+":", 1))
		}
		if strings.Contains(a, "drive=disk0") || strings.HasPrefix(a, "iothread,") {
			qargs = append(qargs, args[i-1], a)
		}
	}
	cmd := exec.Command(d.qemu, qargs...)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := &run{exited: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(r.exited) }()
	guarded := make(chan struct{})
	defer func() {
		_ = cmd.Process.Kill()
		<-r.exited
		<-guarded
		diskPoll, ioErrorFree, werrorArg = poll, least, arg
		d.Close()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for r.q == nil {
		if r.q, err = dialQMP(ctx, "unix", sock); err != nil {
			select {
			case <-r.exited:
				close(guarded)
				t.Fatalf("qemu %q: %s", qargs, out.String())
			case <-ctx.Done():
				close(guarded)
				t.Fatal(err)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	m := &machine{id: "sb", rec: rec, run: r, st: proto.VMStatus{SandboxID: "sb", State: proto.VMRunning}}
	d.mu.Lock()
	d.vms["sb"] = m
	d.mu.Unlock()
	go func() { d.guardDisk(m, r); close(guarded) }()
	reports := func(why string) {
		t.Helper()
		for {
			st, _ := d.Status("sb")
			if st.Paused == why {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("status %+v, want paused %q", st, why)
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	reports(proto.PausedDiskError)
	if _, err := d.Snapshot(vm.WithoutQuiesce(ctx), "sb", "s1"); err != nil {
		t.Fatal(err)
	}
	reports("")
	time.Sleep(500 * time.Millisecond) // the repeated write
	d.mu.Lock()
	top := d.store.abs(m.rec.Disk)
	d.mu.Unlock()
	_ = r.q.cmd(ctx, "quit", nil, nil)
	<-r.exited
	qio(t, top, "read -P 0x31 1M 1") // the first byte of the boot sector
}
