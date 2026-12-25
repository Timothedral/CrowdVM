package server_test

import (
	"strings"
	"testing"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

func spareEnv(t *testing.T, o servertest.NodeOptions) (env *servertest.Env, n *servertest.FakeNode, create func(typ string, more map[string]any) *servertest.Resp) {
	env = servertest.New(t)
	o.Name, o.Capacity = "n", proto.Capacity{VCPU: 8, MemoryMiB: 32768, DiskGiB: 4000, MaxSandboxes: 3}
	n = env.StartNode(o)
	return env, n, func(typ string, more map[string]any) *servertest.Resp {
		body := map[string]any{"type": typ}
		for k, v := range more {
			body[k] = v
		}
		return env.Do(env.AdminKey, "POST", "/api/v1/sandboxes", body)
	}
}

func TestSpareBooksNoCPU(t *testing.T) {
	env, n, create := spareEnv(t, servertest.NodeOptions{Spare: true})
	spare, now := map[string]any{"spare": true, "failFast": true}, map[string]any{"failFast": true}
	r := create("8c4g", spare)
	id := r.Str("sandbox.id")
	if r.Status != 202 || r.Get("sandbox.placement.spare") != true || r.Get("sandbox.snapshots") != false {
		t.Fatalf("spare sandbox: %s", r)
	}
	env.WaitState(env.AdminKey, id, "ready")
	if s, _ := n.Spec(id); !s.Spare || !s.NoSnapshots {
		t.Fatalf("spec: %+v", s)
	}
	if r := create("8c8g", now); r.Status != 202 { // all of the node's vCPUs
		t.Fatalf("a spare sandbox keeps an ordinary one out: %s", r)
	}
	if r := create("2c4g", spare); r.Status != 503 || !strings.Contains(r.String(), "already runs a spare sandbox") && r.Str("code") != "no_ready_machine" {
		t.Fatalf("second spare sandbox on a node: %s", r)
	}
	// It still runs: nothing waited for its room.
	if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") != "ready" {
		t.Fatalf("ended for no reason: %s", r)
	}
	if r := create("16c4g", map[string]any{"spare": true}); r.Status != 409 {
		t.Fatalf("more vCPUs than the node lends: %s", r)
	}
	for _, bad := range []map[string]any{{"spare": true, "snapshots": true}, {"spare": true, "nested": true}, {"spare": true, "placement": map[string]any{"gpu": true}}, {"placement": map[string]any{"spare": true}}} {
		if r := create("small", bad); r.Status != 400 {
			t.Fatalf("%v: %s", bad, r)
		}
	}
}

// An ordinary sandbox that waits for RAM or a place gets the spare one's.
func TestSpareEndsWhenItsRoomIsNeeded(t *testing.T) {
	env, n, create := spareEnv(t, servertest.NodeOptions{Spare: true})
	id := create("4c16g", map[string]any{"spare": true}).Str("sandbox.id")
	env.WaitState(env.AdminKey, id, "ready")
	// Too big even without it: it stays.
	env.WaitState(env.AdminKey, create("2c4g", nil).Str("sandbox.id"), "ready")
	big := create("4c32g", nil).Str("sandbox.id")
	env.S.Reap()
	if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") != "ready" || r.Get("sandbox.spareEnded") != nil {
		t.Fatalf("ended for a sandbox that does not fit anyway: %s", r)
	}
	env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+big+"/stop", nil)

	env.WaitState(env.AdminKey, create("4c24g", nil).Str("sandbox.id"), "ready")
	r := env.WaitState(env.AdminKey, id, "archived")
	if _, there := n.VM(id); there {
		t.Fatal("its machine is still on the node")
	}
	if r = env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Get("sandbox.spareEnded") != true || !strings.Contains(r.Str("sandbox.statusMessage"), "can be started again") {
		t.Fatalf("does not say why it ended: %s", r)
	}
}

// failFast asks for a place now: a spare sandbox must not be the reason for a no.
func TestSpareEndsForFailFast(t *testing.T) {
	env, _, create := spareEnv(t, servertest.NodeOptions{Spare: true})
	id := create("4c16g", map[string]any{"spare": true}).Str("sandbox.id")
	env.WaitState(env.AdminKey, id, "ready")
	fits := func() (n float64) {
		for _, m := range env.Do(env.AdminKey, "GET", "/api/v1/limits", nil).Get("machineTypes").([]any) {
			if m := m.(map[string]any); m["type"] == "large" {
				n = m["fitsNow"].(float64)
			}
		}
		return n
	}
	if n := fits(); n != 1 { // 8 vCPUs
		t.Fatalf("fitsNow next to a spare sandbox: %v", n)
	}
	if r := create("4c64g", map[string]any{"failFast": true}); r.Status == 202 {
		t.Fatalf("bigger than the node: %s", r)
	}
	if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") != "ready" {
		t.Fatalf("ended for nothing: %s", r)
	}
	r := create("4c24g", map[string]any{"failFast": true})
	if r.Status != 202 {
		t.Fatalf("refused because of a spare sandbox: %s", r)
	}
	env.WaitState(env.AdminKey, r.Str("sandbox.id"), "ready")
	env.WaitState(env.AdminKey, id, "archived")
	if r := create("4c24g", map[string]any{"failFast": true}); r.Status != 503 {
		t.Fatalf("no room and no spare sandbox: %s", r)
	}
}

func TestSpareNeedsANodeThatKnowsIt(t *testing.T) {
	_, _, create := spareEnv(t, servertest.NodeOptions{})
	if r := create("small", map[string]any{"spare": true}); r.Status != 503 || !strings.Contains(r.String(), "crowdvm-node too old") {
		t.Fatalf("spare sandbox on an old node: %s", r)
	}
}

// A machine whose CPU is all in use gets no spare sandbox: it would not boot.
func TestSpareNeedsIdleCPU(t *testing.T) {
	env, n, create := spareEnv(t, servertest.NodeOptions{Spare: true})
	load := func(cpu float64) {
		n.SetLoad(&proto.HostLoad{CPUBusy: cpu, MemTotalMiB: 32768, MemAvailMiB: 30000})
	}
	load(1)
	env.Eventually("no room for a spare sandbox", func() bool {
		r := create("2c2g", map[string]any{"spare": true, "failFast": true})
		if r.Status == 202 {
			env.Do(env.AdminKey, "DELETE", "/api/v1/sandboxes/"+r.Str("sandbox.id"), nil, "X-Ascii-Confirm-Delete", r.Str("sandbox.id"))
		}
		return r.Status == 503
	})
	if r := putTask(env, env.AdminKey, 1, 1, nil); r.Status != 503 {
		t.Fatalf("a task: %s", r)
	}
	if r := create("2c2g", map[string]any{"failFast": true}); r.Status != 202 {
		t.Fatalf("an ordinary sandbox: %s", r)
	}
	waits := create("2c2g", map[string]any{"spare": true}).Str("sandbox.id")
	load(0.1)
	env.WaitState(env.AdminKey, waits, "ready")
}
