package server_test

import (
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/compat"
	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

type gpuEnv struct {
	*servertest.Env
	t *testing.T
	n *servertest.FakeNode
}

// gpuNode has GPUs a and b, which it can share or give to one sandbox.
func gpuNode(t *testing.T, memGiB int, gpus ...string) gpuEnv {
	t.Helper()
	env := servertest.New(t)
	var cards []proto.PassthroughGPU
	for _, a := range gpus {
		cards = append(cards, proto.PassthroughGPU{Address: a, Model: "RTX", Shared: &proto.SharedGPU{Vulkan: true}})
	}
	n := env.StartNode(servertest.NodeOptions{Name: "n", PassthroughGPUs: cards, Capacity: proto.Capacity{VCPU: 64, MemoryMiB: memGiB << 10, DiskGiB: 4000, MaxSandboxes: 40}})
	return gpuEnv{env, t, n}
}

func (e gpuEnv) create(placement map[string]any, more ...string) *servertest.Resp {
	body := map[string]any{"placement": placement, "type": "small"}
	for i := 0; i < len(more); i += 2 {
		body[more[i]] = more[i+1]
		if more[i] == "failFast" {
			body[more[i]] = true
		}
	}
	return e.Do(e.AdminKey, "POST", "/api/v1/sandboxes", body)
}

func (e gpuEnv) up(r *servertest.Resp) string {
	e.t.Helper()
	id := r.Str("sandbox.id")
	e.WaitState(e.AdminKey, id, "ready")
	return id
}

func (e gpuEnv) get(id string) *servertest.Resp {
	return e.Do(e.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil)
}

func (e gpuEnv) card(id string) string { s, _ := e.n.Spec(id); return s.GPUCard }

func (e gpuEnv) end(id string) {
	e.t.Helper()
	if r := e.Do(e.AdminKey, "DELETE", "/api/v1/sandboxes/"+id, nil, "X-CrowdVM-Confirm-Delete: "+id); r.Status >= 300 {
		e.t.Fatalf("delete: %s", r)
	}
}

var (
	share = map[string]any{"sharedGpu": "vulkan"}
	whole = map[string]any{"gpu": true}
)

// Small jobs go together on one GPU and leave the other for whoever needs it
// whole; past gpuPack they spread.
func TestGPUsArePacked(t *testing.T) {
	e := gpuNode(t, 256, "a", "b")
	for i, want := range []string{"a", "a", "a", "a", "b", "b", "b", "b", "a"} {
		if got := e.card(e.up(e.create(share))); got != want {
			t.Fatalf("shared sandbox %d is on %q, want %q", i, got, want)
		}
	}
	if r := e.create(whole, "failFast", ""); r.Status != 503 || !strings.Contains(r.String(), "all GPUs in use") || r.Get("error.details.fitsSharedGpu") != true {
		t.Fatalf("whole: %s", r)
	}
}

// One in line for a whole GPU gets the next that empties: no new shared
// sandbox goes on it, and those that came later stay behind.
func TestWholeGPULine(t *testing.T) {
	e := gpuNode(t, 256, "a", "b")
	s1, s2 := e.up(e.create(share)), e.up(e.create(share))
	w1 := e.up(e.create(whole))
	if s, _ := e.n.Spec(w1); !s.GPU || s.GPUCard != "b" {
		t.Fatalf("whole: %+v", s)
	}
	w2 := e.create(whole).Str("sandbox.id")
	w3 := e.create(whole).Str("sandbox.id")
	e.Eventually("both stand in line", func() bool {
		return e.get(w2).Get("sandbox.gpuQueuePlace") == 1. && e.get(w3).Get("sandbox.gpuQueuePlace") == 2.
	})
	if m := e.get(w3).Str("sandbox.statusMessage"); !strings.Contains(m, "place 2") {
		t.Errorf("status: %s", m)
	}
	if r := e.create(share, "failFast", ""); r.Status != 503 || !strings.Contains(r.String(), "kept for the next in line") {
		t.Fatalf("a shared sandbox gets in front of the line: %s", r)
	}
	late := e.create(share).Str("sandbox.id")
	e.end(s1)
	e.S.Reap()
	if st := e.get(late).Str("sandbox.state"); st != "provisioning" {
		t.Fatalf("a later shared sandbox: %s", st)
	}
	// Whoever has a whole one hears that others wait for it.
	r := e.get(w1)
	if n, ok := compat.ParseNotice(r.Header.Get(compat.NoticeHeader)); !ok || n.Kind != compat.NoticeWanted || r.Str("sandbox.gpuWantedSince") == "" {
		t.Errorf("no word to who has the GPU: %q", r.Header.Get(compat.NoticeHeader))
	}
	e.end(s2)
	e.WaitState(e.AdminKey, w2, "ready")
	if got := e.card(w2); got != "a" {
		t.Fatalf("first in line is on %q", got)
	}
	if e.get(w3).Get("sandbox.gpuQueuePlace") != 1. {
		t.Errorf("the next one did not move up: %s", e.get(w3))
	}
	e.end(w1)
	e.WaitState(e.AdminKey, w3, "ready")
	if st := e.get(late).Str("sandbox.state"); st != "provisioning" {
		t.Fatalf("shared while both are whole: %s", st)
	}
	e.end(w2)
	e.WaitState(e.AdminKey, late, "ready")
	if got := e.card(late); got != "a" {
		t.Fatalf("shared again on %q", got)
	}
}

// The room it needs besides the GPU is kept too, for later requests only.
func TestWholeGPULineKeepsRoom(t *testing.T) {
	e := gpuNode(t, 20, "a")
	s1 := e.up(e.create(share)) // 4 GiB
	w := e.create(whole, "type", "4c12g").Str("sandbox.id")
	e.Eventually("in line", func() bool { return e.get(w).Get("sandbox.gpuQueuePlace") == 1. })
	if r := e.create(nil, "type", "2c8g", "failFast", ""); r.Status != 503 {
		t.Fatalf("its memory is taken meanwhile: %s", r)
	}
	e.up(e.create(nil, "type", "small", "failFast", ""))
	e.end(s1)
	e.WaitState(e.AdminKey, w, "ready")
}

// Those that share the GPU the line waits for are told, and later move to
// another one. If nobody waits any more they stay.
func TestSharedGPUMakesWay(t *testing.T) {
	defer func(a, b time.Duration) { server.GPUShareFor, server.GPUMoveNotice = a, b }(server.GPUShareFor, server.GPUMoveNotice)
	server.GPUShareFor, server.GPUMoveNotice = time.Hour, time.Hour
	e := gpuNode(t, 256, "a", "b")
	w1 := e.up(e.create(whole))
	s1 := e.up(e.create(share))
	if e.card(w1) != "a" || e.card(s1) != "b" {
		t.Fatalf("%s %s", e.card(w1), e.card(s1))
	}
	notice := func() (compat.Notice, bool) {
		return compat.ParseNotice(e.get(s1).Header.Get(compat.NoticeHeader))
	}
	w2 := e.create(whole).Str("sandbox.id")
	e.Eventually("in line", func() bool { return e.get(w2).Get("sandbox.gpuQueuePlace") == 1. })
	e.S.Reap()
	if n, ok := notice(); ok {
		t.Fatalf("told at once: %+v", n)
	}
	server.GPUShareFor = 0
	e.S.Reap()
	if n, ok := notice(); !ok || n.Kind != compat.NoticeMoving || !n.GPU || time.Until(n.At) < 50*time.Minute {
		t.Fatalf("not told: %+v %v", n, ok)
	}
	e.end(w2)
	e.S.Reap()
	if n, ok := notice(); ok {
		t.Fatalf("nobody waits: %+v", n)
	}
	server.GPUMoveNotice = 0
	w3 := e.create(whole).Str("sandbox.id")
	e.Eventually("in line", func() bool { return e.get(w3).Get("sandbox.gpuQueuePlace") == 1. })
	e.S.Reap() // tells
	e.S.Reap() // stops
	e.WaitState(e.AdminKey, w3, "ready")
	if got := e.card(w3); got != "b" {
		t.Fatalf("whole on %q", got)
	}
	e.end(w1)
	e.WaitState(e.AdminKey, s1, "ready")
	if got := e.card(s1); got != "a" {
		t.Fatalf("moved to %q", got)
	}
	r := e.Do(e.AdminKey, "GET", "/api/v1/sandboxes/"+s1+"/commands/7", nil)
	if n, ok := compat.ParseNotice(r.Header.Get(compat.NoticeHeader)); !ok || n.Kind != compat.NoticeMoved || !n.GPU {
		t.Fatalf("not told that it moved: %d %+v", r.Status, n)
	}
}

// A GPU that the node cannot share goes to one sandbox at a time as before.
func TestWholeOnlyGPU(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{Name: "n", PassthroughGPUs: []proto.PassthroughGPU{{Address: "a"}}})
	e := gpuEnv{env, t, n}
	if r := e.create(share, "failFast", ""); r.Status != 503 || !strings.Contains(r.String(), "shares no GPU") {
		t.Fatalf("shared: %s", r)
	}
	e.up(e.create(whole))
	if r := e.create(whole, "failFast", ""); r.Status != 503 || !strings.Contains(r.String(), "all GPUs in use") {
		t.Fatalf("second: %s", r)
	}
}
