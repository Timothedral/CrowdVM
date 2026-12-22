package server_test

import (
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// Seen live (22 Dec): a sandbox stopped on a node whose disk budget its own
// layers used up. The node refused the resume, and the server sent it to
// another node through its own nearly full disk.

// overBudget: node a's capacity once its layers used up the budget.
var overBudget = proto.Capacity{VCPU: 16, MemoryMiB: 65536, MaxSandboxes: 20, ResumeDiskGiB: 240}

// stoppedOverBudget: a sandbox stopped on node a, which is over its budget.
// Its layers reach the server only after a.ReleaseUploads.
func stoppedOverBudget(t *testing.T) (env *servertest.Env, a, b *servertest.FakeNode, id string) {
	t.Helper()
	env, a, b = twoNodes(t, servertest.NodeOptions{})
	id = createSandbox(t, env, env.AdminKey, map[string]any{"placement": map[string]any{"node": "a"}})
	env.WaitState(env.AdminKey, id, "ready")
	a.HoldUploads()
	stopUntilArchived(t, env, env.AdminKey, id)
	if _, err := env.S.DB.Exec(`UPDATE sandboxes SET placement='{}' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	a.SetCapacity(overBudget)
	return
}

func resumesOn(t *testing.T, env *servertest.Env, id string, n *servertest.FakeNode, body any) {
	t.Helper()
	if r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/resume", body); r.Status != 202 {
		t.Fatalf("resume: %s", r)
	}
	env.WaitState(env.AdminKey, id, "ready")
	if sb, _ := env.S.SandboxByID(id); sb.NodeID != n.ID {
		t.Fatalf("resumed on %s, want %s", sb.NodeID, n.ID)
	}
}

func TestResumeWhereTheLayersAre(t *testing.T) {
	env, a, b, id := stoppedOverBudget(t)
	resumesOn(t, env, id, a, nil)
	if b.Called("POST /v1/vms") {
		t.Fatal("b was asked too")
	}
	// Only a resume: the budget still holds for a new sandbox and a fork.
	for name, path := range map[string]string{"create": "", "fork": "/" + id + "/fork"} {
		r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes"+path, map[string]any{"failFast": true, "placement": map[string]any{"node": "a"}})
		if r.Status != 503 {
			t.Errorf("%s on a node over its budget: %s", name, r)
		}
	}
}

// The node with the layers refuses the resume (the server's picture of it
// was old): it is asked again, unless its disk is short and another has room.
func TestResumeAfterRefusalByHolder(t *testing.T) {
	defer func(d time.Duration) { server.NodeFullBackoff = d }(server.NodeFullBackoff)
	server.NodeFullBackoff = 50 * time.Millisecond
	refuse := func(a *servertest.FakeNode, msg string) {
		a.RefuseNext("POST /v1/vms", 503, map[string]any{"code": "out_of_capacity", "message": msg})
	}
	onA := map[string]any{"placement": map[string]any{"node": "a"}}

	t.Run("memory, passing", func(t *testing.T) {
		env, a, _, id := stoppedOverBudget(t)
		refuse(a, "not enough memory")
		resumesOn(t, env, id, a, nil)
	})
	t.Run("disk, passing", func(t *testing.T) {
		env, a, _, id := stoppedOverBudget(t)
		refuse(a, "not enough free disk")
		resumesOn(t, env, id, a, onA)
	})
	t.Run("disk, another has room", func(t *testing.T) {
		env, a, b, id := stoppedOverBudget(t)
		refuse(a, "not enough free disk")
		a.ReleaseUploads()
		resumesOn(t, env, id, b, nil)
	})
	t.Run("again and again", func(t *testing.T) { // the wait still ends
		env, a, _, id := stoppedOverBudget(t)
		env.S.Cfg.CapacityWait = 5 * time.Second
		for range 1000 {
			refuse(a, "not enough free disk")
		}
		if r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/resume", onA); r.Status != 202 {
			t.Fatalf("resume: %s", r)
		}
		env.WaitState(env.AdminKey, id, "archived")
		if sb, _ := env.S.SandboxByID(id); !strings.HasPrefix(sb.Error, "out_of_capacity: ") {
			t.Fatalf("error %q", sb.Error)
		}
	})
	t.Run("two in turns", func(t *testing.T) { // each time the other one is asked
		env, a, _, id := stoppedOverBudget(t)
		a.ReleaseUploads()
		c := env.StartNode(servertest.NodeOptions{Name: "c"})
		c.SetCapacity(overBudget)
		sb, _ := env.S.SandboxByID(id)
		if _, err := env.S.DB.Exec(`INSERT INTO snapshot_locations(snapshot_id,node_id) VALUES(?,?)`, sb.HeadSnapshotID, c.ID); err != nil {
			t.Fatal(err)
		}
		env.S.Cfg.CapacityWait = time.Second
		for range 1000 {
			refuse(a, "not enough free disk")
			refuse(c, "not enough free disk")
		}
		if r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status != 202 {
			t.Fatalf("resume: %s", r)
		}
		env.WaitState(env.AdminKey, id, "archived")
		if sb, _ := env.S.SandboxByID(id); !strings.HasPrefix(sb.Error, "out_of_capacity: ") {
			t.Fatalf("error %q", sb.Error)
		}
	})
	t.Run("evacuated", func(t *testing.T) { // stopped with a notice, not failed
		env, a, b := twoNodes(t, servertest.NodeOptions{})
		id := createSandbox(t, env, env.AdminKey, map[string]any{"placement": map[string]any{"node": "a"}})
		env.WaitState(env.AdminKey, id, "ready")
		if _, err := env.S.DB.Exec(`UPDATE sandboxes SET placement='{}' WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		env.S.Cfg.CapacityWait = time.Second
		for range 1000 {
			refuse(b, "not enough memory")
		}
		if r := env.Do(env.AdminKey, "POST", "/api/v1/nodes/"+a.ID+"/evacuate", map[string]any{"graceSec": 0}); r.Status != 200 {
			t.Fatalf("evacuate: %s", r)
		}
		env.Eventually("stranded notice", func() bool { return noticeCount(t, env, id, "evacuation_stranded") == 1 })
		if r := env.WaitState(env.AdminKey, id, "archived"); r.Get("sandbox.error") != nil || !b.Called("POST /v1/vms") {
			t.Fatalf("stranded sandbox: %s", r)
		}
	})
}
