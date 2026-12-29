package node

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

func TestSpareBooksNoCPU(t *testing.T) {
	fakeDrive(t, 5, 5000)
	n := diskTestNode(t) // 8 vCPUs, 16 GiB, 3 sandboxes, paused: "" would start one
	n.cfg.Paused = false
	n.cfg.DiskGiB = 2000
	try := func(id string, vcpu int, spare bool) string {
		s := spec(id)
		s.Size.VCPU, s.Spare = vcpu, spare
		if _, err := n.CreateVM(s); err != nil {
			return err.Error()
		}
		return ""
	}
	if why := try("bx_big", 9, true); !strings.Contains(why, "not enough vCPUs") {
		t.Fatalf("more than the node lends: %q", why)
	}
	if why := try("bx_spare", 8, true); why != "" {
		t.Fatal(why)
	}
	if why := try("bx_all", 8, false); why != "" {
		t.Fatalf("a spare VM keeps an ordinary one out: %s", why)
	}
	if u := n.Usage(); u.VCPU != 8 || u.MemoryMiB != 8192 || u.VMs != 2 {
		t.Fatalf("usage %+v", u)
	}
	if why := try("bx_spare2", 1, true); !strings.Contains(why, "not enough vCPUs (8/8 used, 1 requested)") {
		t.Fatalf("spare VMs with more vCPUs than the node lends: %q", why)
	}
	if why := try("bx_more", 1, false); !strings.Contains(why, "not enough vCPUs") {
		t.Fatalf("booked out: %q", why)
	}
}

func TestSharedCPUBooksNoVCPUs(t *testing.T) {
	fakeDrive(t, 5, 5000)
	n := diskTestNode(t) // 8 vCPUs, 16 GiB, 3 sandboxes
	n.cfg.Paused, n.cfg.DiskGiB = false, 2000
	for i, c := range []struct {
		vcpu   int
		shared bool
		ok     bool
	}{{8, false, true}, {1, false, false}, {6, true, true}, {3, true, false}, {2, true, true}} {
		s := spec(fmt.Sprint("bx_", i))
		s.Size.VCPU, s.SharedCPU = c.vcpu, c.shared
		if _, err := n.CreateVM(s); (err == nil) != c.ok {
			t.Fatalf("VM %d %+v: %v", i, c, err)
		}
	}
	if u := n.Usage(); u.VCPU != 8 || u.VMs != 3 {
		t.Fatalf("usage %+v", u)
	}
}

func TestSpareVMsShareWhatTheNodeLends(t *testing.T) {
	fakeDrive(t, 5, 5000)
	n := diskTestNode(t)
	n.cfg.Paused, n.cfg.DiskGiB = false, 2000
	for i, vcpu := range []int{4, 4, 1} {
		s := spec(fmt.Sprint("bx_", i))
		s.Size.VCPU, s.Spare = vcpu, true
		if _, err := n.CreateVM(s); (err != nil) != (i == 2) {
			t.Fatalf("spare VM %d with %d vCPUs: %v", i, vcpu, err)
		}
	}
	if u := n.Usage(); u.VCPU != 0 || u.VMs != 2 {
		t.Fatalf("usage %+v", u)
	}
}

// A spare VM that uses CPU does not make its node look busy.
func TestSpareLoadDoesNotCount(t *testing.T) {
	n := diskTestNode(t)
	n.drv = pidDriver{n.drv, os.Getpid()}
	s := spec("bx_spare")
	s.Spare = true
	n.vms["bx_spare"] = &vmRec{id: "bx_spare", spec: s, status: proto.VMStatus{State: proto.VMRunning}}
	n.hostLoad()
	stop := make(chan struct{})
	for range 4 {
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
	}
	a := processCPU(os.Getpid())
	time.Sleep(300 * time.Millisecond)
	used := processCPU(os.Getpid()) - a
	l := n.hostLoad()
	close(stop)
	if used < 100*time.Millisecond || used > 10*time.Second {
		t.Fatalf("this process used %s of CPU in 0.3 s with 4 busy threads", used)
	}
	if l == nil || l.CPUPressure != nil {
		t.Fatalf("load %+v: the CPU pressure is the spare VM's own", l)
	}
	if n.spareCPU.used[spareProc{"bx_spare", os.Getpid()}] <= a {
		t.Fatalf("its CPU time was not read: %+v", n.spareCPU)
	}
}
