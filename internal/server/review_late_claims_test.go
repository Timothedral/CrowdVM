package server_test

import (
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// The server restarts while the node is away: its sandbox does not move.
func TestAwayNodeAndServerRestart(t *testing.T) {
	t.Cleanup(server.SetNodeReconnectWindow(0))
	env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{})
	a.Disconnect()
	env.WaitState(env.AdminKey, id, "error")
	restartServer(t, env, nil)
	if err := b.Connect(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // longer than NodeLostGrace
	daysPass(env, id)
	if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.error") != "node_offline" || bootsOf(b) != 0 {
		t.Fatalf("moved: %s", r)
	}
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.WaitState(env.AdminKey, id, "ready")
	if bootsOf(a) != 1 {
		t.Fatal("its machine was started again")
	}
}

// Stopped and resumed on a, where the boot fails; the stop's layer is only
// there. Then a goes away: a plain stop does not go back to the older save.
func TestPlainStopOfAFailedBootKeepsItsLayer(t *testing.T) {
	env, a, _, id, save := awayEnv(t, servertest.NodeOptions{}, true)
	key := env.AdminKey
	a.HoldUploads()
	last := stopUntilArchived(t, env, key, id)
	a.RefuseNext("POST /v1/vms", 500, map[string]any{"error": "qemu"})
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", map[string]any{"placement": map[string]any{"node": "a"}})
	waitError(env, id, "start_failed")
	a.Disconnect()
	time.Sleep(200 * time.Millisecond)
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	time.Sleep(500 * time.Millisecond)
	if h := head(env, id); h != last {
		_, forced := stopStatusLast(env, id)
		t.Fatalf("a plain stop (forced=%v) went back from %s to %s (old save %s): %s", forced, last, h, save, stateOf(env, id))
	}
}

// A first boot that the node took and never finished, then the node is gone: it
// has no save to move with, but a resume starts it elsewhere.
func TestFirstBootThatNeverCameUpCanBeResumed(t *testing.T) {
	env := servertest.New(t, func(c *server.Config) { c.NodeLostGrace = 100 * time.Millisecond })
	key := env.AdminKey
	a := env.StartNode(servertest.NodeOptions{Name: "a", BootDelay: time.Hour})
	id := createSandbox(t, env, key, nil)
	env.Eventually("booting", func() bool { _, ok := a.VM(id); return ok })
	time.Sleep(200 * time.Millisecond) // the node answered
	b := env.StartNode(servertest.NodeOptions{Name: "b"})
	a.Disconnect()
	time.Sleep(500 * time.Millisecond)
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status != 202 {
		t.Fatalf("resume: %s", r)
	}
	env.WaitState(key, id, "ready")
	if bootsOf(b) != 1 {
		t.Fatal("not on b")
	}
}

// Snapshots off: nothing is ever saved, so nothing is lost by a forced stop.
func TestForcedStopWithSnapshotsOff(t *testing.T) {
	env := servertest.New(t, func(c *server.Config) { c.NodeLostGrace = time.Hour })
	key := env.AdminKey
	a := env.StartNode(servertest.NodeOptions{Name: "a"})
	id := createSandbox(t, env, key, map[string]any{"snapshots": false})
	env.WaitState(key, id, "ready")
	a.Disconnect()
	env.WaitState(key, id, "error")
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", map[string]any{"force": true}); r.Status != 202 {
		t.Fatalf("%s", r)
	}
}

// The node is back with the machine just as a resume places the sandbox anew.
func TestMachineBackDuringResumeStays(t *testing.T) {
	env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	a.Disconnect()
	env.WaitState(key, id, "error")
	// Not up yet as far as the server knows, or the resume waits for the node;
	// and the reaper does not move it first.
	set(t, env, `UPDATE sandboxes SET degraded_since=?, extra=json_set(extra,'$.neverUp',json('true')) WHERE id=?`, time.Now().Add(time.Hour).UnixMilli(), id)
	time.Sleep(200 * time.Millisecond)
	if bootsOf(b) != 0 {
		t.Fatal("it moved before the resume")
	}
	release := env.S.HoldPlacement()
	done := make(chan *servertest.Resp)
	go func() { done <- env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil) }()
	time.Sleep(200 * time.Millisecond)
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.Eventually("it is back", func() bool { sb, _ := env.S.SandboxByID(id); return sb.State == "ready" })
	release()
	r := <-done
	time.Sleep(300 * time.Millisecond)
	if _, ok := a.VM(id); !ok || bootsOf(a) != 1 || bootsOf(b) != 0 || stateOf(env, id) != "ready" {
		t.Fatalf("machine gone or doubled: %s, resume said %s", stateOf(env, id), r)
	}
}
