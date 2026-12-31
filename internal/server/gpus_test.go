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

func (e gpuEnv) create(placement map[string]any, more ...any) *servertest.Resp {
	body := map[string]any{"placement": placement, "type": "small"}
	for i := 0; i < len(more); i += 2 {
		body[more[i].(string)] = more[i+1]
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
	if r := e.create(whole, "failFast", true); r.Status != 503 || !strings.Contains(r.String(), "all GPUs in use") || r.Get("error.details.fitsSharedGpu") != true {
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
	if r := e.create(share, "failFast", true); r.Status != 503 || !strings.Contains(r.String(), "kept for the next in line") {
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
	if r := e.create(nil, "type", "2c10g", "failFast", true); r.Status != 503 {
		t.Fatalf("its memory is taken meanwhile: %s", r)
	}
	e.up(e.create(nil, "type", "small", "failFast", true))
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
	if r := e.create(share, "failFast", true); r.Status != 503 || !strings.Contains(r.String(), "shares no GPU") {
		t.Fatalf("shared: %s", r)
	}
	e.up(e.create(whole))
	if r := e.create(whole, "failFast", true); r.Status != 503 || !strings.Contains(r.String(), "all GPUs in use") {
		t.Fatalf("second: %s", r)
	}
}

// Also when the GPU's whole owner is smaller than the next one.
func TestWholeGPULineKeepsRoomPastItsOwner(t *testing.T) {
	e := gpuNode(t, 20, "a")
	w1 := e.up(e.create(whole)) // 4 GiB
	w2 := e.create(whole, "type", "4c12g").Str("sandbox.id")
	e.Eventually("in line", func() bool { return e.get(w2).Get("sandbox.gpuQueuePlace") == 1. })
	if r := e.create(nil, "type", "2c10g", "failFast", true); r.Status != 503 {
		t.Fatalf("its memory is taken meanwhile: %s", r)
	}
	e.up(e.create(nil, "type", "2c8g", "failFast", true))
	e.end(w1)
	e.WaitState(e.AdminKey, w2, "ready")
}

// The line holds the GPU that can come free: not one on a node that gets no new
// sandboxes, nor one whose sandbox would lose its work.
func TestWholeGPULineHoldsOneThatComesFree(t *testing.T) {
	defer func(a, b time.Duration) { server.GPUShareFor, server.GPUMoveNotice = a, b }(server.GPUShareFor, server.GPUMoveNotice)
	server.GPUShareFor, server.GPUMoveNotice = 0, time.Hour
	e := gpuNode(t, 256, "a", "b")
	for range 4 {
		e.up(e.create(share)) // a
	}
	e.up(e.create(share, "snapshots", false))
	old := 0
	e.StartNode(servertest.NodeOptions{Name: "a-old", Gen: &old, PassthroughGPUs: []proto.PassthroughGPU{{Address: "free", Shared: &proto.SharedGPU{Vulkan: true}}}})
	w := e.create(whole).Str("sandbox.id")
	e.Eventually("in line", func() bool { return e.get(w).Get("sandbox.gpuQueuePlace") == 1. })
	for _, n := range e.Do(e.AdminKey, "GET", "/api/v1/nodes", nil).Get("nodes").([]any) {
		for _, c := range n.(map[string]any)["gpuCards"].([]any) {
			if c := c.(map[string]any); c["kept"] != (c["address"] == "a") {
				t.Errorf("%v", c)
			}
		}
	}
}

// Nobody asked for the stop of a move: if its save fails the sandbox runs on,
// and is told again.
func TestGPUMoveNeverForced(t *testing.T) {
	defer func(a, b time.Duration) { server.GPUShareFor, server.GPUMoveNotice = a, b }(server.GPUShareFor, server.GPUMoveNotice)
	server.GPUShareFor, server.GPUMoveNotice = 0, 0
	e := gpuNode(t, 256, "a")
	s1 := e.up(e.create(share, "ttlSeconds", 3600))
	for range 200 {
		e.n.FailNext("POST /v1/vms/" + s1 + "/snapshot")
	}
	ends := e.get(s1).Str("sandbox.archiveAfter")
	w := e.create(whole).Str("sandbox.id")
	e.Eventually("a stop was tried", func() bool { e.S.Reap(); return e.n.Called("POST /v1/vms/" + s1 + "/snapshot") })
	server.GPUMoveNotice = time.Hour
	last := ""
	defer func() {
		if t.Failed() {
			t.Log(last)
		}
	}()
	e.Eventually("told again", func() bool {
		e.S.Reap()
		r := e.get(s1)
		last = r.String()
		return r.Str("sandbox.state") == "ready" && r.Str("sandbox.gpuMoveAt") != "" && r.Str("sandbox.stop.status") == "superseded" && r.Str("sandbox.archiveAfter") != ""
	})
	if n, ok := compat.ParseNotice(e.Do(e.AdminKey, "GET", "/api/v1/sandboxes/"+s1+"/commands/7", nil).Header.Get(compat.NoticeHeader)); !ok || n.Kind != compat.NoticeMoving {
		t.Errorf("notice: %+v", n)
	}
	if got := e.get(s1).Str("sandbox.archiveAfter"); got != ends {
		t.Errorf("ends at %s, before %s", got, ends)
	}
	runs := 0
	if err := e.S.DB.QueryRow(`SELECT COUNT(*) FROM sandbox_runs WHERE sandbox_id=? AND ended_at IS NULL`, s1).Scan(&runs); err != nil || runs != 1 {
		t.Errorf("metered by %d runs (%v)", runs, err)
	}
	e.end(s1)
	e.WaitState(e.AdminKey, w, "ready")
}

// A user's stop of a sandbox that is being moved is one: it stays stopped.
func TestGPUMoveYieldsToAStop(t *testing.T) {
	defer func(a, b time.Duration) { server.GPUShareFor, server.GPUMoveNotice = a, b }(server.GPUShareFor, server.GPUMoveNotice)
	server.GPUShareFor, server.GPUMoveNotice = 0, 0
	e := gpuNode(t, 256, "a", "b")
	s1 := e.up(e.create(share))
	e.up(e.create(whole))
	stopped := make(chan struct{})
	e.n.During("POST /v1/vms/"+s1+"/stop", func() {
		defer close(stopped)
		if r := e.Do(e.AdminKey, "POST", "/api/v1/sandboxes/"+s1+"/stop", nil); r.Status >= 300 {
			t.Errorf("stop: %s", r)
		}
	})
	w := e.create(whole).Str("sandbox.id")
	e.Eventually("moves", func() bool {
		e.S.Reap()
		select {
		case <-stopped:
			return true
		default:
			return false
		}
	})
	e.WaitState(e.AdminKey, w, "ready")
	e.S.Reap()
	if st := e.get(s1).Str("sandbox.state"); st != "archived" {
		t.Errorf("started again: %s", st)
	}
}

// Nodes that refuse do not make the wait in line longer.
func TestWholeGPUWaitEnds(t *testing.T) {
	e := gpuNode(t, 256, "a")
	w1 := e.up(e.create(whole))
	w2 := e.create(whole).Str("sandbox.id")
	deadline := func() string { return e.get(w2).Str("sandbox.waitDeadline") }
	e.Eventually("in line", func() bool { return e.get(w2).Get("sandbox.gpuQueuePlace") == 1. })
	want := deadline()
	e.n.RefuseNext("POST /v1/vms", 503, map[string]any{"ok": false, "error": map[string]any{"code": "out_of_capacity", "message": "GPU a is in use"}})
	time.Sleep(1100 * time.Millisecond) // it is told in seconds
	e.end(w1)
	e.Eventually("refused once", func() bool { e.S.Reap(); return strings.Count(strings.Join(e.n.Calls(), " "), "POST /v1/vms ")+1 >= 2 })
	if got := deadline(); got != "" && got != want {
		t.Errorf("waits until %s, before %s", got, want)
	}
}

// kept: the GPUs that the line holds, of all nodes.
func (e gpuEnv) kept() (out []string) {
	for _, n := range e.Do(e.AdminKey, "GET", "/api/v1/nodes", nil).Get("nodes").([]any) {
		for _, c := range n.(map[string]any)["gpuCards"].([]any) {
			if c := c.(map[string]any); c["kept"] == true {
				out = append(out, c["address"].(string))
			}
		}
	}
	return out
}

func (e gpuEnv) other(memGiB int) *servertest.FakeNode {
	return e.StartNode(servertest.NodeOptions{Name: "m", PassthroughGPUs: []proto.PassthroughGPU{{Address: "m", Shared: &proto.SharedGPU{Vulkan: true}}},
		Capacity: proto.Capacity{VCPU: 64, MemoryMiB: memGiB << 10, DiskGiB: 4000, MaxSandboxes: 40}})
}

func on(node string, p map[string]any) map[string]any {
	out := map[string]any{"node": node}
	for k, v := range p {
		out[k] = v
	}
	return out
}

// A free GPU on a node without the memory for it is of no use to the line.
func TestWholeGPULineHoldsOneWithRoom(t *testing.T) {
	e := gpuNode(t, 20, "a")
	e.other(256)
	e.up(e.create(on("n", nil), "type", "4c16g"))
	s := e.up(e.create(on("m", share)))
	w := e.create(whole, "type", "4c12g").Str("sandbox.id")
	e.Eventually("in line", func() bool { return e.get(w).Get("sandbox.gpuQueuePlace") == 1. })
	if got := e.kept(); len(got) != 1 || got[0] != "m" {
		t.Fatalf("holds %v", got)
	}
	e.end(s)
	e.WaitState(e.AdminKey, w, "ready")
}

// Once told, the sandboxes of one GPU make way, not those of another by turns.
func TestWholeGPULineKeepsToOne(t *testing.T) {
	defer func(a, b time.Duration) { server.GPUShareFor, server.GPUMoveNotice = a, b }(server.GPUShareFor, server.GPUMoveNotice)
	server.GPUShareFor, server.GPUMoveNotice = 0, time.Hour
	e := gpuNode(t, 256, "a")
	m := e.other(256)
	sb := map[string]string{"a": e.up(e.create(on("n", share))), "m": e.up(e.create(on("m", share)))}
	w := e.create(whole).Str("sandbox.id")
	e.Eventually("in line", func() bool { return e.get(w).Get("sandbox.gpuQueuePlace") == 1. })
	e.S.Reap()
	first := e.kept()[0]
	at := e.get(sb[first]).Str("sandbox.gpuMoveAt")
	if at == "" {
		t.Fatal("not told")
	}
	node, other := map[string]*servertest.FakeNode{"a": e.n, "m": m}[first], map[string]string{"a": "m", "m": "a"}[first]
	node.SetLoad(&proto.HostLoad{MemTotalMiB: 65536, MemAvailMiB: 100})
	e.Eventually("short of memory", func() bool {
		return e.create(on(map[string]string{"a": "n", "m": "m"}[first], nil), "failFast", true).Status == 503
	})
	e.S.Reap()
	if got := e.kept(); got[0] != first || e.get(sb[first]).Str("sandbox.gpuMoveAt") != at || e.get(sb[other]).Str("sandbox.gpuMoveAt") != "" {
		t.Fatalf("first %s, then %v", first, got)
	}
}

// Whoever waited too long does not start hours later, out of the blue.
func TestWholeGPUWaitIsOver(t *testing.T) {
	e := gpuNode(t, 256, "a")
	w1 := e.up(e.create(whole))
	w2, w3 := e.create(whole).Str("sandbox.id"), e.create(whole).Str("sandbox.id")
	e.Eventually("in line", func() bool { return e.get(w3).Get("sandbox.gpuQueuePlace") == 2. })
	if _, err := e.S.DB.Exec(`UPDATE sandboxes SET extra=json_set(extra,'$.pendingBoot.deadline',1) WHERE id=?`, w2); err != nil {
		t.Fatal(err)
	}
	e.end(w1)
	e.WaitState(e.AdminKey, w3, "ready")
	e.S.Reap()
	if r := e.get(w2); r.Str("sandbox.state") != "cancelled" {
		t.Fatalf("%s", r)
	}
}
