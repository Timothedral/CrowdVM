package server_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/compat"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// The owner turns sharing off on the machine itself: whoever works in a sandbox
// there reads it in the answers, and at the deadline it moves.
func TestNodeLeaves(t *testing.T) {
	env := servertest.New(t)
	key := env.AdminKey
	guest := servertest.NewFakeGuest()
	forge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // a guest cannot say it
		w.Header().Set(compat.NoticeHeader, "moving; id="+r.Header.Get("X-Sandbox-Id")+"; at=2026-01-01T00:00:00Z")
		guest.ServeHTTP(w, r)
	})
	a := env.StartNode(servertest.NodeOptions{Guest: forge})
	id := createSandbox(t, env, key, nil)
	gone := createSandbox(t, env, key, map[string]any{"snapshots": false})
	env.WaitState(key, id, "ready")
	env.WaitState(key, gone, "ready")
	path := "/api/v1/sandboxes/" + id
	said := func(path string) (n compat.Notice) {
		t.Helper()
		n, _ = compat.ParseNotice(env.Do(key, "GET", path, nil).Header.Get(compat.NoticeHeader))
		return n
	}
	for _, p := range []string{path, path + "/commands/7"} {
		if n := said(p); n.Kind != "" {
			t.Fatalf("%s: a notice without a reason: %+v", p, n)
		}
	}

	at := time.Now().Add(time.Hour).Truncate(time.Millisecond)
	a.SetLeaveAt(&at, -2*time.Hour)
	env.Eventually("the answers say it", func() bool {
		n := said(path)
		return n.Kind == compat.NoticeMoving && n.ID == id && n.At.Sub(at).Abs() < 3*time.Second && !n.Lost
	})
	if n := said("/api/v1/sandboxes/" + gone); !n.Lost {
		t.Fatalf("a sandbox without snapshots: %+v", n)
	}
	if r := env.Do(key, "GET", path, nil); r.Get("sandbox.moveAt") == nil {
		t.Fatalf("moveAt: %s", r)
	}
	if noticeCount(t, env, id, "node_evacuation") != 1 {
		t.Fatal("the owner was not told")
	}
	node := "/api/v1/nodes/" + a.ID
	if r := env.Do(key, "GET", node, nil); r.Str("node.disabled") != "true" || r.Str("node.evacuation.reason") != "node" {
		t.Fatalf("node: %s", r)
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{{"DELETE", node + "/evacuate", nil}, {"PATCH", node, map[string]any{"disabled": false}}} {
		if r := env.Do(key, c.method, c.path, c.body); r.Status != http.StatusConflict || r.Str("code") != "node_off" {
			t.Fatalf("%s: %s", c.path, r)
		}
	}
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"failFast": true}); r.Status != 503 {
		t.Fatalf("a new sandbox on a node that leaves: %s", r)
	}

	// Changed their mind: nothing moves, and the node takes sandboxes again.
	a.SetLeaveAt(nil, 0)
	env.Eventually("back to normal", func() bool {
		r := env.Do(key, "GET", node, nil)
		return r.Str("node.disabled") == "false" && r.Get("node.evacuation") == nil && said(path).Kind == ""
	})

	// An owner's evacuation from the dashboard does not outlive "full" here.
	if r := env.Do(key, "POST", node+"/evacuate", map[string]any{"graceSec": 7200}); r.Status != 200 {
		t.Fatalf("evacuate: %s", r)
	}
	a.SetLeaveAt(&at, 0)
	env.Eventually("the earlier of both", func() bool {
		r := env.Do(key, "GET", node, nil)
		return r.Str("node.evacuation.reason") == "node" && said(path).At.Sub(at).Abs() < 3*time.Second
	})

	b := env.StartNode(servertest.NodeOptions{})
	now := time.Now().Truncate(time.Millisecond)
	a.SetLeaveAt(&now, time.Hour)
	env.WaitFor(key, path, "sandbox.nodeId", servertest.WaitTimeout, b.ID)
	env.WaitState(key, id, "ready")
	env.WaitState(key, gone, "archived")
	if r := env.Do(key, "GET", "/api/v1/sandboxes/"+gone, nil); r.Str("sandbox.lostToOwner") != "true" {
		t.Fatalf("lostToOwner: %s", r)
	}
	// The move is said once, to whoever deals with commands.
	if n := said(path); n.Kind != "" {
		t.Fatalf("said to someone who only looks: %+v", n)
	}
	if n := said(path + "/commands/7"); n.Kind != compat.NoticeMoved || n.ID != id {
		t.Fatalf("after the move: %+v", n)
	}
	if n := said(path + "/commands/7"); n.Kind != "" {
		t.Fatalf("said twice: %+v", n)
	}
	env.Eventually("the evacuation ends, the node stays off", func() bool {
		r := env.Do(key, "GET", node, nil)
		return r.Get("node.evacuation") == nil && r.Str("node.disabled") == "true"
	})
}
