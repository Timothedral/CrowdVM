//go:build linux

package qemu

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/crowdvm/crowdvm/internal/node/vm"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// A guest fills the node's drive as fast as it can while another one works.
// Real VMs on a real small file system: test/e2e/drivefull.sh mounts a tmpfs
// of 3 GiB in a namespace of its own (CROWDVM_SMALL_DIR); half of it is the
// reserve, so a VM that fills it is paused below 768 MiB.
func TestE2EDriveFull(t *testing.T) {
	dir := os.Getenv("CROWDVM_SMALL_DIR")
	if dir == "" {
		t.Skip("run test/e2e/drivefull.sh")
	}
	bin, _ := buildGuest(t)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	sshPub, _ := ssh.NewPublicKey(pub)
	e := &e2e{t: t, signer: signer, pub: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))}
	t0 := time.Now()
	logf := func(f string, a ...any) {
		t.Logf("[%5.1fs] "+f, append([]any{time.Since(t0).Seconds()}, a...)...)
	}
	e.opt = Options{DataDir: dir, GuestBinary: bin, BootTimeout: 2 * time.Minute, Logf: logf}
	ioErrorFree = 256 << 20
	open := func() {
		var err error
		if e.d, err = New(e.opt); err != nil {
			t.Fatal(err)
		}
		// Asserted, so that the test also runs on a driver without the guard.
		if p, ok := any(e.d).(interface{ SetKeepFree(func() int64) }); ok {
			p.SetKeepFree(func() int64 { return 3 << 29 })
		}
	}
	open()
	t.Cleanup(func() {
		for _, s := range e.d.List() {
			e.d.Destroy(context.Background(), s.SandboxID)
		}
		e.d.Close()
	})
	// A symlink: the import renames it, the image stays off the small drive.
	imp := filepath.Join(dir, "import.qcow2")
	if err := os.Symlink(filepath.Join(dir, "images", "import.qcow2"), imp); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Store().ImportImage("test-img", imp); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	mib := func() int64 { f, _ := dataDirFree(dir); return int64(f) >> 20 }
	status := func(id string) string { // of QEMU itself
		var st struct{ Status string }
		e.d.mu.Lock()
		r := e.d.vms[id].run
		e.d.mu.Unlock()
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if r == nil || r.q == nil || r.q.cmd(c, "query-status", nil, &st) != nil {
			return "gone"
		}
		return st.Status
	}
	size := func(id, parent string, boot proto.BootKind) proto.VMSpec {
		sp := e.spec(id, parent, boot)
		sp.Size.VCPU, sp.Size.MemoryMiB, sp.Size.DiskGiB = 2, 768, 8
		return sp
	}
	resize := func(to string) {
		if err := syscall.Mount("none", dir, "tmpfs", syscall.MS_REMOUNT, "size="+to); err != nil {
			t.Fatal(err)
		}
	}
	e.start(size("fills", "", proto.BootCreate))
	e.start(size("works", "", proto.BootCreate))

	e.sh("works", `cat > w.sh <<'X'
for i in $(seq 100000); do echo $i $(date +%s%3N) >> seq.log; sync seq.log; sleep 0.1; done
X
nohup bash w.sh >/dev/null 2>&1 & sleep 0.1`)
	e.sh("fills", `echo base > base.txt; sync
nohup sh -c 'for n in $(seq 1 10); do head -c 60M /dev/urandom > /dev/shm/b; sha256sum < /dev/shm/b >> /dev/shm/sums; for k in 1 2 3 4 5; do dd if=/dev/shm/b of=f$n.$k bs=4M oflag=direct 2>/dev/null; done; done' >/dev/null 2>&1 & sleep 0.1`)

	low, crossed, paused := mib(), time.Time{}, false
	var ownerFailed atomic.Int32
	owner := filepath.Join(dir, "owner")
	for end := time.Now().Add(3 * time.Minute); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		free := mib()
		if low = min(low, free); free < 768 && crossed.IsZero() {
			crossed = time.Now()
		}
		if s := status("fills"); s != "running" {
			logf("the filler is %q %s after the first line, %d MiB free", s, time.Since(crossed).Round(time.Millisecond), free)
			paused = true
			break
		}
	}
	if !paused {
		t.Fatalf("never paused, %d MiB free", mib())
	}
	for range 40 { // 20 s: the other sandbox and the owner go on
		if err := os.WriteFile(owner, make([]byte, 20<<20), 0o600); err != nil {
			ownerFailed.Add(1)
		}
		low = min(low, mib())
		time.Sleep(500 * time.Millisecond)
	}
	os.Remove(owner)
	st, _ := e.d.Status("fills")
	logf("20 s later: filler %q %+v; the other %q; lowest free %d MiB; the owner's writes that failed: %d of 40", status("fills"), st, status("works"), low, ownerFailed.Load())
	if low < 200 || ownerFailed.Load() > 0 {
		t.Errorf("the drive ran down to %d MiB, %d writes of the owner failed", low, ownerFailed.Load())
	}
	if s := status("works"); s != "running" {
		t.Errorf("the working sandbox is %q", s)
	} else {
		logf("the working sandbox: %s", e.sh("works", `awk 'NR>1{d=$2-t; if(d>m)m=d} {t=$2} END{print NR" lines, longest gap "m" ms"}' seq.log`))
	}
	if !strings.Contains(fmt.Sprintf("%+v", st), "node_disk_full") || st.GuestReady {
		t.Errorf("the paused sandbox reports %+v", st)
	}

	// The node restarts (an update): the pause survives, the VM too, past the boot timeout.
	pid := e.d.PID("fills")
	e.d.Close()
	e.opt.BootTimeout = 20 * time.Second
	open()
	time.Sleep(e.opt.BootTimeout + 5*time.Second)
	st, _ = e.d.Status("fills")
	logf("%s after a node restart: %+v", e.opt.BootTimeout+5*time.Second, st)
	if syscall.Kill(pid, 0) != nil || !strings.Contains(fmt.Sprintf("%+v", st), "node_disk_full") {
		t.Fatal("the pause did not survive a node restart")
	}
	e.d.Close()
	e.opt.BootTimeout = 2 * time.Minute
	open() // the second restart in a row
	reports := func() string { st, _ := e.d.Status("fills"); return fmt.Sprintf("%+v", st) }
	for end := time.Now().Add(20 * time.Second); !strings.Contains(reports(), "node_disk_full"); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("after a second restart: %s", reports())
		}
	}
	logf("paused after a second restart too, %d MiB free", mib())
	if mib() < low-150 {
		t.Errorf("the restarts let it write %d MiB", low-mib())
	}

	// There is room again: it goes on by itself, everything it wrote is right.
	resize("5g")
	freed := time.Now()
	for status("fills") != "running" && time.Since(freed) < 30*time.Second {
		time.Sleep(20 * time.Millisecond)
	}
	logf("goes on %s after there was room (%q)", time.Since(freed).Round(10*time.Millisecond), status("fills"))
	e.wait("fills")
	bad := e.sh("fills", `pkill -f u[r]andom; pkill dd; sleep 1; n=0; bad=0; i=0
while read s _; do i=$((i+1)); for k in 1 2 3 4 5; do f=f$i.$k; [ "$(stat -c %s $f 2>/dev/null)" = 62914560 ] || continue; n=$((n+1)); [ "$(sha256sum < $f | cut -d' ' -f1)" = $s ] || bad=$((bad+1)); done; done < /dev/shm/sums
echo "$n files, $bad wrong, kernel errors: $(sudo dmesg | grep -ciE 'I/O error|EXT4-fs error|remount')"`)
	logf("%s", bad)
	if !strings.Contains(bad, " 0 wrong, kernel errors: 0") || strings.HasPrefix(bad, "0 files") {
		t.Errorf("after the pause: %s", bad)
	}

	// Paused again with data only in its memory: a stop saves that too.
	e.sh("fills", "rm f*; sync; sudo fstrim -a")
	resize("3g")
	e.sh("fills", `echo 60000 | sudo tee /proc/sys/vm/dirty_writeback_centisecs /proc/sys/vm/dirty_expire_centisecs >/dev/null
mkdir new; for i in $(seq 200); do echo $i > new/$i; done; echo precious > unsynced.txt
nohup sh -c 'sleep 3; while :; do dd if=/dev/zero bs=1M count=8 2>/dev/null | tr "\0" x | dd of=y bs=1M conv=notrunc oflag=direct 2>/dev/null; done' >/dev/null 2>&1 & sleep 0.1`)
	f, _ := os.Create(filepath.Join(dir, "ballast"))
	if err := syscall.Fallocate(int(f.Fd()), 0, 0, (mib()-450)<<20); err != nil {
		t.Fatal(err)
	}
	f.Close()
	for end := time.Now().Add(30 * time.Second); status("fills") == "running" && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	logf("before the stop: %q, %d MiB free", status("fills"), mib())
	if p, ok := any(e.d).(interface { // what Node.StopVM does
		Unpause(context.Context, string, bool) bool
	}); ok {
		p.Unpause(ctx, "fills", true)
		if err := e.d.guest(e.d.vms["fills"]).Post(ctx, "/v1/internal/prepare-stop", proto.PrepareStopRequest{Force: true, Freeze: true}, time.Minute); err != nil {
			t.Fatalf("prepare-stop of the paused VM: %v", err)
		}
	}
	ref, err := e.d.Stop(vm.AsPeriodic(ctx), "fills", "s1", true)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "ballast"))
	e.start(size("fills", ref.ID, proto.BootResume))
	if got := e.sh("fills", "cat base.txt unsynced.txt 2>&1 | tr '\\n' ' '; ls new | wc -l"); got != "base precious 200" {
		t.Errorf("after stop and resume: %q", got)
	} else {
		logf("after stop and resume: %s", got)
	}
}
