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
	if r := create("2c4g", spare); r.Status != 503 || r.Code() != "no_ready_machine" || !strings.Contains(r.String(), "n: its spare sandboxes have 8 of at most 8 vCPUs, 2 more needed") {
		t.Fatalf("more spare vCPUs than the node lends: %s", r)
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

// Several spare sandboxes share a node, and as many end as an ordinary one needs.
func TestManySpares(t *testing.T) {
	env, _, create := spareEnv(t, servertest.NodeOptions{Spare: true})
	spare := map[string]any{"spare": true, "failFast": true}
	state := func(id string) string {
		return env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.state")
	}
	var ids []string
	for _, typ := range []string{"2c8g", "2c4g", "2c8g"} { // 20 of 32 GiB
		r := create(typ, spare)
		if r.Status != 202 {
			t.Fatalf("spare sandbox %d: %s", len(ids)+1, r)
		}
		ids = append(ids, r.Str("sandbox.id"))
		env.WaitState(env.AdminKey, ids[len(ids)-1], "ready")
	}
	// A place and 8 GiB: the newest is enough.
	r := create("2c16g", map[string]any{"failFast": true})
	if r.Status != 202 {
		t.Fatalf("kept out by spare sandboxes: %s", r)
	}
	big := r.Str("sandbox.id")
	env.WaitState(env.AdminKey, big, "ready")
	env.WaitState(env.AdminKey, ids[2], "archived")
	if a, b := state(ids[0]), state(ids[1]); a != "ready" || b != "ready" {
		t.Fatalf("more ended than needed: %s, %s", a, b)
	}
	env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+big+"/stop", nil)
	env.WaitState(env.AdminKey, big, "archived")
	// Nearly all of the RAM: both have to go.
	r = create("2c30g", map[string]any{"failFast": true})
	if r.Status != 202 {
		t.Fatalf("kept out by two spare sandboxes: %s", r)
	}
	env.WaitState(env.AdminKey, r.Str("sandbox.id"), "ready")
	for _, id := range ids[:2] {
		env.WaitState(env.AdminKey, id, "archived")
	}
}

func TestManySparesNeedIdleCPU(t *testing.T) {
	env, n, create := spareEnv(t, servertest.NodeOptions{Spare: true})
	spare := map[string]any{"spare": true, "failFast": true}
	env.WaitState(env.AdminKey, create("2c4g", spare).Str("sandbox.id"), "ready")
	// The smoothed 20 % and what the spare one uses would still be below the limit.
	n.SetLoad(&proto.HostLoad{CPUBusy: 0.2, MemTotalMiB: 32768, MemAvailMiB: 30000})
	n.SetLoad(&proto.HostLoad{CPUBusy: 0.5, CPUSpare: 0.4, MemTotalMiB: 32768, MemAvailMiB: 30000})
	env.Eventually("the first one uses all that is idle", func() bool {
		r := create("2c2g", spare)
		if r.Status == 202 {
			env.Do(env.AdminKey, "DELETE", "/api/v1/sandboxes/"+r.Str("sandbox.id"), nil, "X-Ascii-Confirm-Delete", r.Str("sandbox.id"))
		}
		return r.Status == 503 && strings.Contains(r.String(), "n: no idle CPU for a spare sandbox")
	})
}

func TestOldNodesTakeOneSpare(t *testing.T) {
	env, _, create := spareEnv(t, servertest.NodeOptions{Spare: true, OneSpare: true})
	spare := map[string]any{"spare": true, "failFast": true}
	env.WaitState(env.AdminKey, create("2c4g", spare).Str("sandbox.id"), "ready")
	if r := create("2c4g", spare); r.Status != 503 || !strings.Contains(r.String(), "n: already runs a spare sandbox") {
		t.Fatalf("second spare sandbox on an old node: %s", r)
	}
}

// A refusal names each node that would do, and why it has no room.
func TestRefusalsSayWhy(t *testing.T) {
	env, n, create := spareEnv(t, servertest.NodeOptions{})
	now := map[string]any{"failFast": true}
	env.WaitState(env.AdminKey, create("6c24g", now).Str("sandbox.id"), "ready")
	for typ, want := range map[string]string{
		"4c4g":  "No machine has room for a 4c4g sandbox right now: n: 2 of 8 vCPUs free, 4 needed.",
		"2c16g": "No machine has room for a 2c16g sandbox right now: n: 8 of 32 GB RAM free, 16 needed.",
	} {
		if r := create(typ, now); r.Status != 503 || r.Code() != "no_ready_machine" || !strings.Contains(r.String(), want) {
			t.Errorf("%s: %s", typ, r)
		}
	}
	n.Close()
	env.Eventually("no node is online", func() bool {
		r := create("2c2g", now)
		return r.Status == 503 && strings.Contains(r.String(), "right now: no node is online.")
	})
	env.StartNode(servertest.NodeOptions{Name: "other"})
	if r := create("2c2g", map[string]any{"failFast": true, "placement": map[string]any{"node": "n"}}); r.Status != 503 || !strings.Contains(r.String(), "right now: n is offline.") {
		t.Fatalf("its node is offline: %s", r)
	}
}

// One that is big enough ends instead of two smaller ones.
func TestFewestSparesEnd(t *testing.T) {
	env, _, create := spareEnv(t, servertest.NodeOptions{Spare: true})
	var ids []string
	for _, typ := range []string{"2c8g", "2c4g", "2c4g"} {
		ids = append(ids, create(typ, map[string]any{"spare": true}).Str("sandbox.id"))
		env.WaitState(env.AdminKey, ids[len(ids)-1], "ready")
	}
	if !env.S.FitsWithout("2c24g", ids[1], ids[2]) || env.S.FitsWithout("2c24g", ids[2]) {
		t.Fatal("the test needs a size that takes the room of both small ones")
	}
	env.WaitState(env.AdminKey, create("2c24g", map[string]any{"failFast": true}).Str("sandbox.id"), "ready")
	env.WaitState(env.AdminKey, ids[0], "archived")
	for _, id := range ids[1:] {
		if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") != "ready" {
			t.Errorf("more ended than needed: %s", r)
		}
	}
	// What has ended already makes no room twice.
	if env.S.FitsWithout("2c8g", ids[0]) {
		t.Error("the room of a sandbox that is gone counts again")
	}
}

func TestSpareEndsForFailFastFork(t *testing.T) {
	env, _, create := spareEnv(t, servertest.NodeOptions{Spare: true})
	src := create("2c12g", nil).Str("sandbox.id")
	env.WaitState(env.AdminKey, src, "ready")
	spare := create("2c12g", map[string]any{"spare": true}).Str("sandbox.id")
	env.WaitState(env.AdminKey, spare, "ready")
	r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+src+"/fork", map[string]any{"failFast": true})
	if r.Status != 202 {
		t.Fatalf("refused because of a spare sandbox: %s", r)
	}
	env.WaitState(env.AdminKey, r.Str("sandbox.id"), "ready")
	env.WaitState(env.AdminKey, spare, "archived")
}

// An agent that finds no room learns that idle CPU is there, without knowing
// about spare sandboxes.
func TestNoRoomPointsToIdleCPU(t *testing.T) {
	env, n, create := spareEnv(t, servertest.NodeOptions{Spare: true})
	n.SetLoad(&proto.HostLoad{CPUBusy: 0.25, MemTotalMiB: 32768, MemAvailMiB: 24576})
	env.WaitState(env.AdminKey, create("8c8g", nil).Str("sandbox.id"), "ready")
	fits := func(size string) (now, spare any) {
		for _, m := range env.Do(env.AdminKey, "GET", "/api/v1/limits", nil).Get("machineTypes").([]any) {
			if m := m.(map[string]any); m["type"] == size {
				return m["fitsNow"], m["fitsSpare"]
			}
		}
		return nil, nil
	}
	if now, spare := fits("small"); now != 0.0 || spare != 2.0 { // 3 sandboxes at most
		t.Errorf("small fits %v, %v as spare; want 0 and 2", now, spare)
	}
	fast := map[string]any{"failFast": true}
	if r := create("4c4g", fast); r.Status != 503 || r.Get("error.details.fitsSpare") != true || !strings.Contains(r.String(), "--spare") {
		t.Errorf("no room, but idle CPU: %s", r)
	}
	if r := create("4c4g", map[string]any{"failFast": true, "snapshots": true}); r.Status != 503 || strings.Contains(r.String(), "--spare") {
		t.Errorf("a spare sandbox cannot keep snapshots: %s", r)
	}
	wait := create("4c4g", nil)
	if s := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+wait.Str("sandbox.id"), nil); s.Get("sandbox.fitsSpare") != true || !strings.Contains(s.Str("sandbox.statusMessage"), "--spare") {
		t.Errorf("a sandbox that waits does not say it: %s", s)
	}

	for range 20 { // the server smooths it
		n.SetLoad(&proto.HostLoad{CPUBusy: 0.95, MemTotalMiB: 32768, MemAvailMiB: 24576})
	}
	if _, spare := fits("small"); spare != 0.0 {
		t.Errorf("busy machine: %v fit as spare", spare)
	}
	if r := create("4c4g", fast); r.Status != 503 || strings.Contains(r.String(), "--spare") {
		t.Errorf("no idle CPU: %s", r)
	}
	env.Eventually("the hint of the one that waits goes", func() bool {
		return env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+wait.Str("sandbox.id"), nil).Get("sandbox.fitsSpare") == nil
	})
}
