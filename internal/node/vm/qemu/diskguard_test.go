package qemu

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// fakeQEMU answers QMP for one VM: its run state and what it wrote.
type fakeQEMU struct {
	mu     sync.Mutex
	status string
	wrote  int64
	conts  int
}

func (f *fakeQEMU) set(fn func()) { f.mu.Lock(); fn(); f.mu.Unlock() }

func (f *fakeQEMU) get() (string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, f.conts
}

func (f *fakeQEMU) serve(c net.Conn) {
	defer c.Close()
	fmt.Fprintln(c, `{"QMP":{"version":{},"capabilities":[]}}`)
	for dec := json.NewDecoder(c); ; {
		var req struct {
			Execute string
			ID      int
		}
		if dec.Decode(&req) != nil {
			return
		}
		f.mu.Lock()
		ret := "{}"
		switch req.Execute {
		case "query-status":
			ret = fmt.Sprintf(`{"status":%q}`, f.status)
		case "query-blockstats":
			ret = fmt.Sprintf(`[{"device":"disk0","stats":{"wr_bytes":%d}}]`, f.wrote)
		case "stop":
			f.status = "paused"
		case "cont":
			f.conts++
			f.status = "running"
		}
		f.mu.Unlock()
		fmt.Fprintf(c, `{"return":%s,"id":%d}`+"\n", ret, req.ID)
	}
}

// guarded is a driver whose drive has free MiB left (keep of them wanted by the
// owner), looked at every few ms.
type guarded struct {
	*Driver
	t  *testing.T
	mu sync.Mutex
	mb uint64
}

func newGuarded(t *testing.T, keepMiB, freeMiB uint64) *guarded {
	g := &guarded{t: t, mb: freeMiB, Driver: &Driver{opt: Options{DataDir: t.TempDir(), Logf: t.Logf, BootTimeout: time.Second},
		vms: map[string]*machine{}, changed: make(chan struct{})}}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	g.SetKeepFree(func() int64 { return int64(keepMiB) << 20 })
	free, poll, least := dataDirFree, diskPoll, ioErrorFree
	dataDirFree = func(string) (uint64, error) { g.mu.Lock(); defer g.mu.Unlock(); return g.mb << 20, nil }
	diskPoll, ioErrorFree = 20*time.Millisecond, 100<<20
	t.Cleanup(func() {
		g.cancel()
		dataDirFree, diskPoll, ioErrorFree = free, poll, least
	})
	return g
}

func (g *guarded) free(mib uint64) { g.mu.Lock(); g.mb = mib; g.mu.Unlock() }

func (g *guarded) vm(id string, f *fakeQEMU) (*machine, *run) {
	g.t.Helper()
	sock := filepath.Join(g.t.TempDir(), "q.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		g.t.Skip(err)
	}
	go func() {
		defer l.Close()
		if c, err := l.Accept(); err == nil {
			f.serve(c)
		}
	}()
	q, err := dialQMP(context.Background(), "unix", sock)
	if err != nil {
		g.t.Fatal(err)
	}
	r := &run{q: q, exited: make(chan struct{})}
	m := &machine{id: id, run: r, st: proto.VMStatus{SandboxID: id, State: proto.VMRunning, GuestReady: true}}
	g.Driver.mu.Lock()
	g.vms[id] = m
	g.Driver.mu.Unlock()
	ended := make(chan struct{})
	g.t.Cleanup(func() { close(r.exited); q.close(); <-ended })
	go func() { g.guardDisk(m, r); close(ended) }()
	return m, r
}

func (g *guarded) wait(id, paused string) {
	g.t.Helper()
	var st proto.VMStatus
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if st, _ = g.Status(id); st.Paused == paused && st.GuestReady == (paused == "") {
			return
		}
	}
	g.t.Fatalf("%s: %+v, want paused %q", id, st, paused)
}

func TestGuardPausesWhoFillsTheDrive(t *testing.T) {
	g := newGuarded(t, 1024, 2000)
	fast, slow, idle := &fakeQEMU{status: "running"}, &fakeQEMU{status: "running"}, &fakeQEMU{status: "running"}
	g.vm("fast", fast)
	g.vm("slow", slow)
	g.vm("idle", idle)
	writing := make(chan struct{})
	defer close(writing)
	go func() {
		for {
			select {
			case <-writing:
				return
			case <-time.After(5 * time.Millisecond):
			}
			fast.set(func() {
				if fast.status == "running" {
					fast.wrote += 8 << 20
				}
			})
			slow.set(func() {
				if slow.status == "running" {
					slow.wrote += 4 << 10
				}
			})
		}
	}()
	time.Sleep(200 * time.Millisecond)
	g.free(600) // the reserve is touched: nobody is paused yet
	time.Sleep(200 * time.Millisecond)
	for _, id := range []string{"fast", "slow", "idle"} {
		g.wait(id, "")
	}
	g.free(500) // under half of it
	g.wait("fast", proto.PausedDiskFull)
	time.Sleep(200 * time.Millisecond)
	g.wait("slow", "")
	g.free(250) // under a quarter: whoever writes at all
	g.wait("slow", proto.PausedDiskFull)
	time.Sleep(100 * time.Millisecond)
	g.wait("idle", "")
	g.free(700) // not enough to go on
	time.Sleep(200 * time.Millisecond)
	if _, n := fast.get(); n != 0 {
		t.Fatal("continued below 3/4 of the reserve")
	}
	g.free(800)
	g.wait("fast", "")
	g.wait("slow", "")
}

// Without a reserve only qemu itself pauses, at the write that failed.
func TestGuardContinuesAfterENOSPC(t *testing.T) {
	g := newGuarded(t, 0, 0)
	f := &fakeQEMU{status: "io-error"}
	g.vm("a", f)
	g.wait("a", proto.PausedDiskFull)
	if _, n := f.get(); n != 0 {
		t.Fatal("continued on a full drive")
	}
	g.free(200)
	g.wait("a", "")
	if _, n := f.get(); n != 1 {
		t.Fatalf("cont sent %d times, want once", n)
	}
}

// Before a stop the guest of a paused VM runs once more, until a quarter of the
// reserve is left.
func TestUnpauseForAStop(t *testing.T) {
	g := newGuarded(t, 1024, 400)
	f := &fakeQEMU{status: "paused"}
	g.vm("a", f)
	g.wait("a", proto.PausedDiskFull)
	if !g.Unpause(context.Background(), "a", true) {
		t.Fatal("not known as paused")
	}
	g.wait("a", "")
	g.Unpause(context.Background(), "a", true) // a stop of the VM that runs again
	f.set(func() { f.wrote += 300 << 20 })
	time.Sleep(200 * time.Millisecond)
	g.wait("a", "")
	if g.Unpause(context.Background(), "a", false) {
		t.Fatal("was not paused in between")
	}
	g.Unpause(context.Background(), "a", true)
	g.free(200)
	time.Sleep(50 * time.Millisecond)
	f.set(func() { f.wrote += 1 << 20 })
	g.wait("a", proto.PausedDiskFull)
	g.free(1000) // it goes on by itself, but its stop had less time
	g.wait("a", "")
	if !g.Unpause(context.Background(), "a", false) {
		t.Fatal("the pause in between is not known")
	}
}

// Every try of a stop lets the guest write a little: not from the last eighth.
func TestUnpauseLeavesTheLastEighth(t *testing.T) {
	g := newGuarded(t, 1024, 120)
	f := &fakeQEMU{status: "paused"}
	g.vm("a", f)
	g.wait("a", proto.PausedDiskFull)
	if !g.Unpause(context.Background(), "a", true) {
		t.Fatal("not known as paused")
	}
	if st, n := f.get(); st != "paused" || n != 0 {
		t.Fatalf("%s, cont sent %d times", st, n)
	}
}

// A node that restarts while a VM is paused must not kill it: its guest cannot
// answer within the boot timeout.
func TestBootTimeoutWaitsForAPausedVM(t *testing.T) {
	g := newGuarded(t, 1024, 400)
	g.opt.BootTimeout = 200 * time.Millisecond
	f := &fakeQEMU{status: "paused"}
	m, r := g.vm("a", f)
	g.setState(m, proto.VMStarting, "") // as adoptAll does
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close() // accepts, but never answers
	m.rec.Port = l.Addr().(*net.TCPAddr).Port
	time.Sleep(50 * time.Millisecond)
	go g.waitBoot(m, r)
	time.Sleep(time.Second)
	if st, _ := g.Status("a"); st.State != proto.VMStarting || r.intended.Load() {
		t.Fatalf("killed while paused: %+v", st)
	}
}

// On Windows a full drive is not ENOSPC to QEMU: any failed write must pause.
func TestWerror(t *testing.T) {
	old := werrorArg
	defer func() { werrorArg = old }()
	d := &Driver{store: &store{dir: "/d"}, accel: "kvm"}
	for goos, want := range map[string]bool{"windows": true, "linux": false} {
		werrorArg = werror(goos)
		a := strings.Join(mustArgs(t, d, vmRecord{Spec: proto.VMSpec{SandboxID: "sb"}, Disk: "disks/a.qcow2"}, "/d", 1, "", "q"), " ")
		if strings.Contains(a, "detect-zeroes=unmap,werror=stop") != want {
			t.Errorf("%s: %s", goos, a)
		}
	}
}
