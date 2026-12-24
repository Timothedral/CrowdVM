package server_test

import (
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// Requests that found no room leave one row each: who, what, and how long it
// waited.
func TestAuditNoRoom(t *testing.T) {
	env := servertest.New(t)
	env.StartNode(servertest.NodeOptions{Name: "a", Capacity: proto.Capacity{VCPU: 4, MemoryMiB: 8 << 10, DiskGiB: 4000, MaxSandboxes: 200}})
	key := env.AdminKey
	stopped := createSandbox(t, env, key, nil)
	env.WaitState(key, stopped, "ready")
	stopUntilArchived(t, env, key, stopped)
	full := createSandbox(t, env, key, nil)
	env.WaitState(key, full, "ready")

	last := func(what, op, node string, waits any) {
		t.Helper()
		r := env.Do(key, "GET", "/api/v1/audit-events?action=sandbox.no_room", nil)
		if r.Str("events.0.data.op") != op || r.Str("events.0.data.size") != "default" || r.Str("events.0.data.node") != node || r.Get("events.0.data.waits") != waits ||
			r.Str("events.0.data.reason") == "" || r.Get("events.0.actorId") == nil || r.Get("events.0.apiKeyId") == nil || r.Get("events.0.data.waitedSeconds") != nil {
			t.Fatalf("%s: %s", what, r)
		}
	}
	env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"failFast": true, "placement": map[string]any{"node": "a"}})
	last("refused create", "create", "a", false)
	env.Do(key, "POST", "/api/v1/sandboxes/"+full+"/fork", map[string]any{"failFast": true})
	last("refused fork", "fork", "", false)
	env.Do(key, "POST", "/api/v1/sandboxes/"+stopped+"/resume", map[string]any{"failFast": true})
	last("refused resume", "resume", "", false)
	env.Do(key, "POST", "/api/v1/sandboxes/"+stopped+"/resume", map[string]any{"failFast": true}) // at once again: no new row

	id := createSandbox(t, env, key, nil)
	last("queued create", "create", "", true)
	_, _ = env.S.DB.Exec(`UPDATE audit_events SET at=at-90000 WHERE target=? AND action='sandbox.no_room'`, id)
	_, _ = env.S.DB.Exec(`INSERT INTO audit_events(at,action,target,data) VALUES(1,'sandbox.old',?,'{}')`, id)
	_, _ = env.S.DB.Exec(`UPDATE audit_events SET action='sandbox.no_room', data='{"waits":true}', id=-1 WHERE action='sandbox.old'`) // a wait the user gave up
	env.Do(key, "DELETE", "/api/v1/sandboxes/"+full, nil, "X-CrowdVM-Confirm-Delete: "+full)
	env.Eventually("placed", func() bool { env.S.Reap(); sb, _ := env.S.SandboxByID(id); return sb.NodeID != "" })
	var n, waited int
	_ = env.S.DB.QueryRow(`SELECT COUNT(*), MAX(json_extract(data,'$.waitedSeconds')) FROM audit_events WHERE action='sandbox.no_room' AND id>0`).Scan(&n, &waited)
	if n != 4 || waited < 90 {
		t.Fatalf("%d rows, waited %d s", n, waited)
	}
	_ = env.S.DB.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE id=-1 AND json_extract(data,'$.waitedSeconds') IS NULL`).Scan(&n)
	if n != 1 {
		t.Fatal("an earlier wait that the user gave up was counted")
	}
}

// Who waits for room starts when a stop ends, not at the next reaper pass.
func TestRoomOfAStopIsUsedAtOnce(t *testing.T) {
	env := servertest.New(t, func(c *server.Config) { c.ReaperInterval = time.Hour })
	env.StartNode(servertest.NodeOptions{Name: "a", Capacity: proto.Capacity{VCPU: 4, MemoryMiB: 8 << 10, DiskGiB: 4000, MaxSandboxes: 200}})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	waiter := createSandbox(t, env, key, nil)
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.WaitState(key, waiter, "ready")
}
