package server_test

import (
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

func stateOf(env *servertest.Env, id string) string {
	return env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.state")
}

func set(t *testing.T, env *servertest.Env, q string, args ...any) {
	t.Helper()
	if _, err := env.S.DB.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

// A resume that waited for a stop is over once a later resume cancelled that
// stop: the next stop stays a stop.
func TestCancelledStopForgetsTheWaitingResume(t *testing.T) {
	env, a, _, id, _ := awayEnv(t, servertest.NodeOptions{}, true)
	key := env.AdminKey
	a.Disconnect()
	env.WaitState(key, id, "error")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	time.Sleep(100 * time.Millisecond)
	set(t, env, `UPDATE stops SET last_attempt_at=? WHERE sandbox_id=?`, time.Now().Add(time.Hour).UnixMilli(), id) // no attempt just now
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Get("stopCancelled") != true {
		t.Fatalf("not cancelled: %s", r)
	}
	env.WaitState(key, id, "ready")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.Eventually("the stop ends", func() bool { st, _ := stopStatusLast(env, id); return st == "completed" })
	time.Sleep(500 * time.Millisecond)
	if st := stateOf(env, id); st != "archived" || bootsOf(a) != 1 {
		t.Fatalf("started again by itself: %s, %d boots", st, bootsOf(a))
	}
}

func stopStatusLast(env *servertest.Env, id string) (status string, forced bool) {
	_ = env.S.DB.QueryRow(`SELECT st.status, st.forced FROM stops st JOIN sandboxes b ON b.stop_id=st.id WHERE b.id=?`, id).Scan(&status, &forced)
	return
}

// The node was away for days and is back past its grace; saves fail so far. The stop gets its 3 days of attempts before the work is given up.
func TestStopIsNotForcedSoonAfterTheNodeIsBack(t *testing.T) {
	t.Cleanup(server.SetNodeBackGrace(0)) // after the server is closed
	env, a, _, id, save := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	a.Disconnect()
	env.WaitState(key, id, "error")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	for range 100 {
		a.RefuseNext("POST /v1/vms/"+id+"/stop", 500, map[string]any{"error": "no space left on device"})
		a.RefuseNext("GET /v1/vms/"+id+"/guest/health", 500, map[string]any{"error": "x"})
	}
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	retryStop(env, id)
	time.Sleep(200 * time.Millisecond)
	set(t, env, `UPDATE stops SET requested_at=? WHERE sandbox_id=?`, time.Now().Add(-5*24*time.Hour).UnixMilli(), id)
	env.S.Reap()
	time.Sleep(500 * time.Millisecond)
	if _, forced := stopStatusLast(env, id); forced || stateOf(env, id) != "archiving" {
		t.Fatalf("forced=%v after a moment of attempts: %s, head %s (old save %s), warnings %d", forced, stateOf(env, id), head(env, id), save, noticeCount(t, env, id, "stop_failing_warning"))
	}
}

// The machine is gone from its node, which is online: the stop goes back to the
// last save, and says so.
func TestStopOfALostMachineTellsItsOwner(t *testing.T) {
	env, a, _, id, save := awayEnv(t, servertest.NodeOptions{HeartbeatInterval: time.Hour})
	a.DropVM(id)
	stopUntilArchived(t, env, env.AdminKey, id)
	if head(env, id) != save || noticeCount(t, env, id, "went_back") != 1 {
		t.Fatalf("head %s, save %s, %d notices", head(env, id), save, noticeCount(t, env, id, "went_back"))
	}
}

// cutBoot: sandbox id was starting on a when the server was restarted, and a
// has no machine of it. boot is what the server wrote down about the boot.
func cutBoot(t *testing.T, env *servertest.Env, a *servertest.FakeNode, id, state, boot string, neverUp bool) {
	t.Helper()
	restartServer(t, env, func() { a.DropVM(id) })
	up := "json('null')"
	if neverUp {
		up = "json('true')"
	}
	set(t, env, `UPDATE sandboxes SET state=?, extra=json_set(extra,'$.boot',json(?),'$.neverUp',`+up+`) WHERE id=?`, state, boot, id)
}

// A recover whose machine is lost with the restart goes back to the last save.
func TestCutRecoverTellsItsOwner(t *testing.T) {
	env, a, _, id, save := awayEnv(t, servertest.NodeOptions{}, true)
	cutBoot(t, env, a, id, "provisioned", `{"run":1,"kind":"create","firstBoot":true}`, false)
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.WaitState(env.AdminKey, id, "ready")
	if sp, _ := a.Spec(id); sp.ParentID != save || noticeCount(t, env, id, "went_back") != 1 {
		t.Fatalf("booted from %q, save %s, %d notices", sp.ParentID, save, noticeCount(t, env, id, "went_back"))
	}
}

// 0.1.5, back to 0.1.4, 0.1.5 again: extra.boot is about an older boot.
func TestCutBootWithAnOldRecord(t *testing.T) {
	for _, boot := range []string{`{"run":1,"kind":"create","firstBoot":true}`, `{"run":1,"kind":"resume","parent":"OLD"}`} {
		env, a, _, id, old := awayEnv(t, servertest.NodeOptions{}, true)
		last := stopUntilArchived(t, env, env.AdminKey, id)
		b := boot
		if i := len(b); i > 0 && b[len(b)-5:] == `OLD"}` {
			b = b[:len(b)-5] + old + `"}`
		}
		cutBoot(t, env, a, id, "provisioning", b, true)
		if err := a.Connect(); err != nil {
			t.Fatal(err)
		}
		env.WaitState(env.AdminKey, id, "ready")
		if sp, _ := a.Spec(id); sp.ParentID != last {
			t.Errorf("%s: booted from %q, the last stop is %s", b, sp.ParentID, last)
		}
	}
}

// While a cut boot waits for room, nothing runs and nothing is billed.
func TestCutBootThatWaitsIsNotBilled(t *testing.T) {
	env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{}, true)
	cutBoot(t, env, a, id, "provisioned", `{"run":1}`, true)
	full := proto.Capacity{VCPU: 1, MemoryMiB: 1024, DiskGiB: 1, MaxSandboxes: 1}
	b.Close()
	a.RefuseNext("POST /v1/vms", 503, map[string]any{"code": "out_of_capacity", "message": "x"})
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	a.SetCapacity(full)
	env.Eventually("it waits", func() bool { sb, _ := env.S.SandboxByID(id); return sb.NodeID == "" })
	var open int
	_ = env.S.DB.QueryRow(`SELECT COUNT(*) FROM sandbox_runs WHERE sandbox_id=? AND ended_at IS NULL`, id).Scan(&open)
	if open != 0 {
		t.Fatalf("%d open runs of a sandbox without a machine", open)
	}
}

// Stopped, and the node went away before it uploaded the layer: a forced stop
// is the way out here too.
func TestForcedStopOfAStoppedSandboxWithoutItsLayer(t *testing.T) {
	env, a, _, id, save := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	a.HoldUploads()
	stopUntilArchived(t, env, key, id)
	a.Disconnect()
	time.Sleep(200 * time.Millisecond)
	r1 := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	r2 := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", map[string]any{"force": true})
	r3 := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	if r1.Status != 409 || r3.Status != 202 || head(env, id) != save {
		t.Fatalf("resume: %s\nforced stop: %d\nresume: %s", r1, r2.Status, r3)
	}
}

// An evacuated sandbox whose move the restart cut off: when no node has room,
// its owner is told that it was stopped.
func TestCutEvacuationStillTellsItsOwner(t *testing.T) {
	env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{}, true)
	key := env.AdminKey
	b.During("POST /v1/vms", func() { time.Sleep(300 * time.Millisecond) })
	env.Do(key, "POST", "/api/v1/nodes/"+a.ID+"/evacuate", map[string]any{"graceSec": 0})
	env.Eventually("the move is under way", func() bool { return bootsOf(b) == 1 })
	restartServer(t, env, func() { b.DropVM(id) })
	env.S.Cfg.CapacityWait = 300 * time.Millisecond
	for range 100 {
		b.RefuseNext("POST /v1/vms", 503, map[string]any{"code": "out_of_capacity", "message": "memory"})
	}
	if st := stateOf(env, id); st != "provisioning" {
		t.Skip("the boot was through: " + st)
	}
	if err := b.Connect(); err != nil {
		t.Fatal(err)
	}
	b.SetCapacity(proto.Capacity{VCPU: 1, MemoryMiB: 1024, DiskGiB: 1, MaxSandboxes: 1})
	env.WaitState(key, id, "archived")
	if noticeCount(t, env, id, "evacuation_stranded") != 1 {
		t.Fatalf("no notice: %s", env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil))
	}
}

// A stop that ends while a waiting boot is being placed stays a stop.
func TestStopWhileAWaitingBootIsPlaced(t *testing.T) {
	env, a, _, id, _ := awayEnv(t, servertest.NodeOptions{}, true)
	key := env.AdminKey
	stopUntilArchived(t, env, key, id)
	defer func(d time.Duration) { server.NodeFullBackoff = d }(server.NodeFullBackoff)
	server.NodeFullBackoff = time.Hour
	a.RefuseNext("POST /v1/vms", 503, map[string]any{"code": "out_of_capacity", "message": "memory"})
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", map[string]any{"placement": map[string]any{"node": "a"}})
	env.Eventually("it waits", func() bool { sb, _ := env.S.SandboxByID(id); return sb.NodeID == "" && sb.State == "provisioning" })
	release := env.S.HoldPlacement()
	set(t, env, `UPDATE sandboxes SET extra=json_remove(extra,'$.pendingBoot.notBefore') WHERE id=?`, id)
	done := make(chan bool)
	go func() { done <- env.S.TryPlace(id) }()
	time.Sleep(200 * time.Millisecond)
	if err := env.S.RequestStop(id, "test"); err != nil {
		t.Fatal(err)
	}
	env.WaitState(key, id, "archived")
	release()
	<-done
	time.Sleep(500 * time.Millisecond)
	if st := stateOf(env, id); st != "archived" {
		t.Fatalf("the stopped sandbox is %s", st)
	}
}

// failFast, and the node died under the boot after the server had noticed.
func TestFailFastBootOfADeadNodeSaysWhy(t *testing.T) {
	env, a, _, id, _ := awayEnv(t, servertest.NodeOptions{}, true)
	a.Disconnect()
	env.WaitState(env.AdminKey, id, "error")
	set(t, env, `UPDATE sandboxes SET extra=json_set(extra,'$.neverUp',json('true')) WHERE id=?`, id)
	env.S.LoseFailFastAnswer(id)
	if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") == "error" && r.Get("sandbox.error") == nil {
		t.Fatalf("an error without a reason: %s", r.Str("sandbox.state"))
	}
}
