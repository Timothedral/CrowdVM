package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

func TestGPUHelperMovesAll(t *testing.T) {
	h := gpuHost{goos: "linux", helper: func(context.Context, ...string) (string, error) {
		return "0000:81:00.0 vfio-pci\n0000:c1:00.0 nvidia\n", nil
	}}
	for addrs, want := range map[string]bool{"0000:81:00.0": true, "0000:81:00.0,0000:c1:00.0": true, "0000:81:00.0,0000:01:00.0": false} {
		if got := h.switches(context.Background(), strings.Split(addrs, ",")); got != want {
			t.Errorf("%s: %v", addrs, got)
		}
	}
	h.helper = func(context.Context, ...string) (string, error) { return "", errors.New("a password is required") }
	if h.switches(context.Background(), []string{"0000:81:00.0"}) {
		t.Error("without the helper")
	}
}

type shareDriver struct{ *fakeDriver }

func (shareDriver) CardShare(context.Context, string) (*proto.SharedGPU, error) {
	return &proto.SharedGPU{Vulkan: true}, nil
}

// A GPU is moved both ways before it is offered, then to what each VM needs.
// Sharers and a VM that has it to itself never meet.
func TestGPUSwitch(t *testing.T) {
	const card = "0000:0b:00.0"
	h, _ := fakeGPUHost(t, "nvidia", "nvidia")
	var moves []string
	inUse := false
	h.helper = func(_ context.Context, a ...string) (string, error) {
		moves = append(moves, a[0])
		if inUse {
			return "", errors.New("in use on this machine by ollama (7)")
		}
		drv := map[string]string{gpuShare: "nvidia", gpuWhole: "vfio-pci"}[a[0]]
		for _, f := range []string{card, "0000:0b:00.1"} {
			l := filepath.Join(h.sys, "bus/pci/devices", f, "driver")
			os.Remove(l)
			os.Symlink("../../../bus/pci/drivers/"+drv, l)
		}
		return "", nil
	}
	said := func() string { s := strings.Join(moves, " "); moves = nil; return s }

	e := start(t, nil)
	e.srv.putImage("img1", []byte("base"))
	n := e.node
	n.mu.Lock()
	n.drv = shareDriver{e.drv}
	n.mu.Unlock()
	n.cfgMu.Lock()
	n.cfg.GPU.Passthrough = []string{card}
	n.cfgMu.Unlock()
	n.gpuSwitch = &gpuSwitch{host: h, checked: map[string]bool{}, busy: map[string]bool{}}

	inUse = true
	if err := n.checkSwitchGPU(context.Background(), card); err == nil || len(n.gpus) != 0 {
		t.Fatalf("offered while a program has it: %v %v", err, n.gpus)
	}
	inUse = false
	said()
	if err := n.checkSwitchGPU(context.Background(), card); err != nil || said() != "whole share" {
		t.Fatal(err)
	}
	if len(n.gpus) != 1 || n.gpus[0].Shared == nil || !n.gpus[0].Shared.Vulkan || len(n.gpus[0].Functions) != 2 {
		t.Fatalf("%+v", n.gpus)
	}
	if err := n.checkSwitchGPU(context.Background(), card); err != nil || said() != "" {
		t.Fatal("looked again")
	}

	create := func(id string, whole bool) error {
		s := spec(id)
		s.GPUCard, s.GPU = card, whole
		if !whole {
			s.SharedGPU = "vulkan"
		}
		_, err := n.CreateVM(s)
		return err
	}
	refused := func(id string, whole bool) {
		t.Helper()
		var c *capacityError
		if err := create(id, whole); !errors.As(err, &c) || e.vmState(id).State != "" {
			t.Fatalf("%s: %v", id, err)
		}
	}
	for _, id := range []string{"s1", "s2"} {
		if err := create(id, false); err != nil {
			t.Fatal(err)
		}
	}
	if said() != "share share" {
		t.Fatal("not made ready for sharing")
	}
	refused("w", true)
	if m := said(); m != "" {
		t.Fatalf("taken from under two VMs: %s", m)
	}
	for _, id := range []string{"s1", "s2"} {
		if err := n.DestroyVM(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	inUse = true
	refused("w", true)
	inUse = false
	said()
	if err := create("w", true); err != nil || said() != "whole" {
		t.Fatal(err)
	}
	refused("s3", false)

	// A restart gets the GPU back first, unless another VM has it by now.
	fail := func(id string) {
		r := n.rec(id)
		n.setState(r, func(s *proto.VMStatus) { s.State = proto.VMError })
	}
	e.waitState(t, "w", proto.VMRunning)
	fail("w")
	if err := create("s4", false); err != nil || said() != "share" {
		t.Fatal(err)
	}
	var c *capacityError
	if _, err := n.RestartVM(context.Background(), "w"); !errors.As(err, &c) || said() != "" || active(n.rec("w").status.State) {
		t.Fatalf("restarted on a GPU that others use: %v", err)
	}
	if err := n.DestroyVM(context.Background(), "s4"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.RestartVM(context.Background(), "w"); err != nil || said() != "whole" {
		t.Fatalf("restart: %v", err)
	}
	if err := n.DestroyVM(context.Background(), "w"); err != nil {
		t.Fatal(err)
	}

	// Deleted while its GPU is on the move: the GPU stays its own until then.
	atMove, goOn := make(chan struct{}), make(chan struct{})
	move := n.gpuSwitch.host.helper
	n.gpuSwitch.host.helper = func(ctx context.Context, a ...string) (string, error) {
		close(atMove)
		<-goOn
		return move(ctx, a...)
	}
	created, gone := make(chan error, 1), make(chan error, 1)
	go func() { created <- create("s5", false) }()
	<-atMove
	go func() { gone <- n.DestroyVM(context.Background(), "s5") }()
	select {
	case <-gone:
		t.Fatal("destroyed during the move")
	case <-time.After(50 * time.Millisecond):
	}
	refused("w2", true)
	close(goOn)
	<-created
	<-gone
	n.gpuSwitch.host.helper = move
	if err := create("w2", true); err != nil {
		t.Fatal(err)
	}

	// While a failed VM takes its GPU back, the driver still reports the failure.
	e.waitState(t, "w2", proto.VMRunning)
	n.stopWatch(n.rec("w2"))
	fail("w2")
	atMove, goOn = make(chan struct{}), make(chan struct{})
	n.gpuSwitch.host.helper = func(ctx context.Context, a ...string) (string, error) {
		close(atMove)
		<-goOn
		return move(ctx, a...)
	}
	again := make(chan error, 1)
	go func() { _, err := n.RestartVM(context.Background(), "w2"); again <- err }()
	<-atMove
	n.onDriverStatus(proto.VMStatus{SandboxID: "w2", State: proto.VMError, Error: "died"})
	refused("s6", false)
	close(goOn)
	if err := <-again; err != nil {
		t.Fatal(err)
	}
	n.gpuSwitch.host.helper = move
	refused("s6", false)
	if err := n.DestroyVM(context.Background(), "w2"); err != nil {
		t.Fatal(err)
	}

	// A delete that waited for a VM that got no GPU is not about the next one.
	never := &vmRec{id: "s7", spec: spec("s7"), status: proto.VMStatus{State: proto.VMStarting}}
	never.op.Lock()
	n.mu.Lock()
	n.vms["s7"] = never
	n.mu.Unlock()
	go func() { gone <- n.DestroyVM(context.Background(), "s7") }()
	time.Sleep(50 * time.Millisecond)
	n.mu.Lock()
	delete(n.vms, "s7")
	n.mu.Unlock()
	if err := create("s7", false); err != nil {
		t.Fatal(err)
	}
	e.waitState(t, "s7", proto.VMRunning)
	never.op.Unlock()
	if err := <-gone; err != nil || n.rec("s7") == nil || e.vmState("s7").State != proto.VMRunning {
		t.Fatalf("a delete from before took it: %v", err)
	}

	// One that gets no GPU leaves what was there: a stopped VM with its disk.
	fail("s7")
	was := n.rec("s7")
	inUse = true
	if err := create("s7", false); err == nil || n.rec("s7") != was {
		t.Fatalf("%v", err)
	}
}
