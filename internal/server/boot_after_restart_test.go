package server_test

import (
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// restartServer replaces the server of env by a new one on the same data; while
// it is down, meanwhile runs. Nodes have to connect again.
func restartServer(t *testing.T, env *servertest.Env, meanwhile func()) {
	t.Helper()
	cfg := env.S.Cfg
	if err := env.S.Close(); err != nil {
		t.Fatal(err)
	}
	if meanwhile != nil {
		meanwhile()
	}
	s, err := server.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	env.S, env.HTTP.Config.Handler = s, s.Handler()
}

// A boot that waits for a layer when the server restarts goes on, on its node
// and from that layer.
func TestBootGoesOnAfterServerRestart(t *testing.T) {
	env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{}, true)
	key := env.AdminKey
	a.HoldUploads()
	stop := stopUntilArchived(t, env, key, id)
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", map[string]any{"placement": map[string]any{"node": "b"}})
	restartServer(t, env, nil)
	if r := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") != "provisioning" {
		t.Fatalf("after the restart: %s", r)
	}
	a.ReleaseUploads()
	for _, n := range []*servertest.FakeNode{a, b} {
		if err := n.Connect(); err != nil {
			t.Fatal(err)
		}
	}
	env.WaitState(key, id, "ready")
	if spec, _ := b.Spec(id); spec.ParentID != stop || bootsOf(a) != 1 || bootsOf(b) != 1 {
		t.Fatalf("booted from %q, want %s; boots: a %d, b %d", spec.ParentID, stop, bootsOf(a), bootsOf(b))
	}
}

// The first boot of a sandbox, cut before (gone) or after its node had the
// machine: that machine is kept, never a second one started.
func TestCreateGoesOnAfterServerRestart(t *testing.T) {
	for _, gone := range []bool{true, false} {
		env := servertest.New(t)
		key := env.AdminKey
		a := env.StartNode(servertest.NodeOptions{Name: "a", BootDelay: 300 * time.Millisecond})
		b := env.StartNode(servertest.NodeOptions{Name: "b"})
		id := createSandbox(t, env, key, map[string]any{"placement": map[string]any{"node": "a"}})
		env.Eventually("the node starts it", func() bool { return bootsOf(a) == 1 })
		want := 1
		restartServer(t, env, func() {
			if gone {
				a.DropVM(id)
				want++
			}
		})
		for _, n := range []*servertest.FakeNode{b, a} {
			if err := n.Connect(); err != nil {
				t.Fatal(err)
			}
		}
		env.WaitState(key, id, "ready")
		if bootsOf(a) != want || bootsOf(b) != 0 {
			t.Fatalf("gone=%v: %d boots on a, want %d; %d on b", gone, bootsOf(a), want, bootsOf(b))
		}
	}
}
