package server_test

import (
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// The last save can be a day older than the disk on the node, so the server
// never goes back to it by itself.

// daysPass moves everything the server measures holds and stops by into the past.
func daysPass(env *servertest.Env, id string) {
	old := time.Now().Add(-5 * 24 * time.Hour).UnixMilli()
	_, _ = env.S.DB.Exec(`UPDATE stops SET requested_at=?, last_attempt_at=1 WHERE sandbox_id=?`, old, id)
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET updated_at=?, degraded_since=?, extra=json_set(extra,'$.errorSince',?) WHERE id=?`, old, old, old, id)
	_, _ = env.S.DB.Exec(`UPDATE nodes SET last_seen_at=?`, old)
	for range 3 {
		env.S.Reap()
		time.Sleep(50 * time.Millisecond)
	}
}

func TestSandboxWaitsForItsNode(t *testing.T) {
	for _, days := range []bool{false, true} {
		env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{})
		key := env.AdminKey
		a.Disconnect()
		env.WaitState(key, id, "error")
		time.Sleep(200 * time.Millisecond) // longer than NodeLostGrace
		env.S.Reap()
		if days {
			daysPass(env, id)
		}
		for _, call := range []string{"resume", "commands", "recover"} { // all say the same: where the work is, since when, the way out
			r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/"+call, map[string]any{"command": "true"})
			if s := r.String(); r.Status != 409 || r.Str("code") != "node_offline" || r.Get("error.details.retryable") != false ||
				!strings.Contains(s, "The node a of this sandbox is away since 20") || !strings.Contains(s, "last save (20") || !strings.Contains(s, "stop --force "+id) {
				t.Fatalf("%s while the node is away: %s", call, r)
			}
		}
		if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/fork", nil); r.Status != 409 || r.Str("code") != "node_offline" {
			t.Fatalf("fork of a disk that is away: %s", r)
		}
		if r := env.Do(key, "DELETE", "/api/v1/nodes/"+a.ID, nil); r.Status != 409 || r.Str("code") != "node_busy" {
			t.Fatalf("removing a node with work on it: %s", r)
		}
		if r := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") != "error" || r.Str("sandbox.error") != "node_offline" || bootsOf(b) != 0 {
			t.Fatalf("gave up on the node: %s", r)
		}
		if err := a.Connect(); err != nil {
			t.Fatal(err)
		}
		env.WaitState(key, id, "ready")
		env.S.Reap()
		if _, ok := a.VM(id); !ok || bootsOf(a) != 1 || bootsOf(b) != 0 {
			t.Fatal("the machine did not just go on")
		}
	}
}

func TestStopWaitsForItsNode(t *testing.T) {
	env, a, b, id, save := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	a.Disconnect()
	env.WaitState(key, id, "error")
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil); r.Status != 202 || !strings.Contains(r.Str("message"), "The node a of") || !strings.Contains(r.Str("message"), "stop --force "+id) {
		t.Fatalf("stop while the node is away: %s", r)
	}
	time.Sleep(200 * time.Millisecond)
	daysPass(env, id)
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status != 202 || !strings.Contains(r.String(), "its stop ends by itself") || !strings.Contains(r.String(), "stop --force") {
		t.Fatalf("resume while the stop waits: %s", r)
	}
	if r := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") != "archiving" {
		t.Fatalf("the stop gave up on the node: %s", r)
	}
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	_, _ = env.S.DB.Exec(`UPDATE stops SET last_attempt_at=1 WHERE sandbox_id=?`, id)
	env.WaitState(key, id, "ready") // stopped, saved and started again
	if h := head(env, id); h == save || h == "" || bootsOf(a) != 2 || bootsOf(b) != 0 {
		t.Fatalf("went on from %q, the old save is %s", h, save)
	}
}

func TestForcedStopIsTheWayOut(t *testing.T) {
	env, a, b, id, save := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	a.Disconnect()
	env.WaitState(key, id, "error")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", map[string]any{"force": true})
	env.WaitState(key, id, "archived")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	env.WaitState(key, id, "ready")
	if sp, _ := b.Spec(id); sp.ParentID != save {
		t.Fatalf("started from %q, want the save %s", sp.ParentID, save)
	}
}

// The node dropped during the boot and came back with the machine up: from then
// on it holds work like any other.
func TestBootFinishedWhileAwayHoldsWork(t *testing.T) {
	env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	a.Disconnect()
	env.WaitState(key, id, "error")
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET extra=json_set(extra,'$.neverUp',json('true')) WHERE id=?`, id) // as during its boot
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.WaitState(key, id, "ready")
	a.Disconnect()
	env.WaitState(key, id, "error")
	time.Sleep(200 * time.Millisecond) // longer than NodeLostGrace
	env.S.Reap()
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status != 409 || r.Str("code") != "node_offline" || bootsOf(b) != 0 {
		t.Fatalf("resume while the node is away: %s", r)
	}
}

// Stopped and started again right away, then the node drops before the boot is
// through and before the stop's layer is uploaded: that layer is work too.
func TestUnsentStopOfAnUnfinishedBootWaits(t *testing.T) {
	env, a, b, id, save := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	a.HoldUploads()
	stop := stopUntilArchived(t, env, key, id)
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", map[string]any{"placement": map[string]any{"node": "a"}})
	env.WaitState(key, id, "ready")
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET placement='{}', extra=json_set(extra,'$.neverUp',json('true')) WHERE id=?`, id) // as during its boot
	a.Disconnect()
	env.WaitState(key, id, "error")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	time.Sleep(200 * time.Millisecond) // longer than NodeLostGrace
	daysPass(env, id)
	if h := head(env, id); h != stop || h == save || bootsOf(b) != 0 {
		t.Fatalf("head %s, want the stop's layer %s", h, stop)
	}
}

// A boot that never came up holds nothing: it starts elsewhere as before.
func TestBootThatNeverCameUpMovesOn(t *testing.T) {
	env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	saved := stopUntilArchived(t, env, key, id)
	env.Eventually("the stop is stored", func() bool { _, up, _, _ := snapRow(t, env, saved); return up })
	slow := env.StartNode(servertest.NodeOptions{Name: "slow", BootDelay: time.Hour})
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", map[string]any{"placement": map[string]any{"prefer": "slow", "node": "slow"}})
	env.Eventually("the boot is under way", func() bool { _, ok := slow.VM(id); return ok })
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET placement='{}' WHERE id=?`, id)
	slow.Disconnect()
	env.Eventually("it starts elsewhere", func() bool {
		env.S.Reap()
		_, x := a.VM(id)
		_, y := b.VM(id)
		return x || y
	})
	env.WaitState(key, id, "ready")
}

// Without any save there is nothing to go on from: a forced stop would leave
// a sandbox that can never start again.
func TestNeverSavedSandboxIsNotForced(t *testing.T) {
	env := servertest.New(t, func(c *server.Config) { c.NodeLostGrace = 100 * time.Millisecond })
	key := env.AdminKey
	a := env.StartNode(servertest.NodeOptions{Name: "a"})
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	a.Disconnect()
	env.WaitState(key, id, "error")
	time.Sleep(200 * time.Millisecond)
	for _, call := range []string{"stop", "resume"} {
		r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/"+call, map[string]any{"force": true})
		if s := r.String(); r.Status != 409 || !strings.Contains(s, "never saved") || !strings.Contains(s, "crowdvm delete "+id) || strings.Contains(s, "stop --force") {
			t.Fatalf("%s: %s", call, r)
		}
	}
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.WaitState(key, id, "ready")
}

// Its disk on the node is the only one: an evacuation is not done before it is
// saved, and the node is not removed.
func TestEvacuationSavesFailedMachines(t *testing.T) {
	env, a, b, id, save := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	a.SetVMState(id, proto.VMError, false, "qemu exited")
	waitError(env, id, "qemu exited")
	if r := env.Do(key, "DELETE", "/api/v1/nodes/"+a.ID, nil); r.Status != 409 || r.Str("code") != "node_busy" {
		t.Fatalf("removing a node with work on it: %s", r)
	}
	env.Do(key, "POST", "/api/v1/nodes/"+a.ID+"/evacuate", map[string]any{"graceSec": 0})
	env.Eventually("it moved", func() bool { env.S.Reap(); return bootsOf(b) == 1 })
	env.WaitState(key, id, "ready")
	if sp, _ := b.Spec(id); sp.ParentID == save || sp.ParentID != head(env, id) {
		t.Fatalf("moved with the disk %s, the old save is %s", sp.ParentID, save)
	}
}

// The node came back without the machine: nothing newer is left, and the owner
// is told which state the sandbox went back to.
func TestLostMachineTellsItsOwner(t *testing.T) {
	env, a, _, id, _ := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	a.Disconnect()
	env.WaitState(key, id, "error")
	a.DropVM(id)
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.WaitState(key, id, "ready")
	if r := env.Do(key, "GET", "/api/v1/notices", nil); !strings.Contains(string(r.Body), "went back to its last save") {
		t.Fatalf("no notice: %s", r)
	}
}

// A fork that the server never heard of again starts from a layer that only its
// node has: a stop does not go back to an older one.
func TestStopOfANewForkWaitsForItsLayer(t *testing.T) {
	env, a, _, src, save := awayEnv(t, servertest.NodeOptions{BootDelay: time.Second})
	key := env.AdminKey
	a.HoldUploads()
	id := env.Do(key, "POST", "/api/v1/sandboxes/"+src+"/fork", nil).Str("sandbox.id")
	env.Eventually("the server knows that the node starts it", func() bool {
		var direct string
		_ = env.S.DB.QueryRow(`SELECT COALESCE(direct,'') FROM sandboxes WHERE id=?`, id).Scan(&direct)
		return strings.Contains(direct, "ssh")
	})
	a.Disconnect()
	env.WaitState(key, id, "error")
	layer := head(env, id)
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	time.Sleep(200 * time.Millisecond) // longer than NodeLostGrace
	retryStop(env, id)
	time.Sleep(100 * time.Millisecond)
	if st := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.state"); st != "archiving" || layer == save || head(env, id) != layer {
		t.Fatalf("%s, head %s; it starts from %s, the older save is %s", st, head(env, id), layer, save)
	}
	a.ReleaseUploads()
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	waitStopped(env, id)
	if h := head(env, id); h == save || !a.HasSnapshot(h) {
		t.Fatalf("head %s, the older save is %s", h, save)
	}
}

// The database fails to say when the node was last seen: no reason to give up
// on it. A node that is not there any more is.
func TestFailedReadIsNoLostNode(t *testing.T) {
	env, a, _, id, _ := awayEnv(t, servertest.NodeOptions{})
	a.Disconnect()
	env.WaitState(env.AdminKey, id, "error")
	rename := func(from, to string) {
		if _, err := env.S.DB.Exec(`ALTER TABLE nodes RENAME COLUMN ` + from + ` TO ` + to); err != nil {
			t.Fatal(err)
		}
	}
	rename("last_seen_at", "broken")
	lost := env.S.NodeLost(id)
	rename("broken", "last_seen_at")
	if lost {
		t.Fatal("a failed read counts as a lost node")
	}
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET node_id='node_removed' WHERE id=?`, id)
	if !env.S.NodeLost(id) {
		t.Fatal("a removed node does not count as lost")
	}
}

// The reaper runs just as a node is back after days, before its first report:
// the sandbox goes on, it is not stopped for having been in error for 3 days.
func TestNodeBackAfterDaysIsNotStopped(t *testing.T) {
	env, _, _, id, _ := awayEnv(t, servertest.NodeOptions{HeartbeatInterval: time.Hour})
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET state='error', error='node_offline' WHERE id=?`, id)
	daysPass(env, id)
	if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") != "error" {
		t.Fatalf("stopped: %s", r)
	}
}

// With snapshots off the disk on the node is the only one: no timer gives up
// on it, and no answer says that it is gone.
func TestSandboxWithoutSavesWaitsForItsNode(t *testing.T) {
	env := servertest.New(t, func(c *server.Config) { c.NodeLostGrace = 100 * time.Millisecond })
	key := env.AdminKey
	a := env.StartNode(servertest.NodeOptions{Name: "a"})
	id := createSandbox(t, env, key, map[string]any{"snapshots": false, "ttlSeconds": 3600})
	env.WaitState(key, id, "ready")
	a.Disconnect()
	env.WaitState(key, id, "error")
	time.Sleep(200 * time.Millisecond)
	daysPass(env, id)
	for _, call := range []string{"resume", "commands", "recover", "stop"} {
		r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/"+call, map[string]any{"command": "true"})
		if s := r.String(); r.Status != 409 || r.Str("code") != "node_offline" || r.Get("error.details.retryable") != false ||
			!strings.Contains(s, "never saved") || !strings.Contains(s, "crowdvm delete "+id) {
			t.Fatalf("%s while the node is away: %s", call, r)
		}
	}
	if r := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") != "error" {
		t.Fatalf("gave up on the node: %s", r)
	}
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET archive_after=1 WHERE id=?`, id) // the auto-stop was due meanwhile
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.WaitState(key, id, "ready")
	env.S.Reap()
	time.Sleep(100 * time.Millisecond)
	if _, ok := a.VM(id); !ok || bootsOf(a) != 1 || env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.state") != "ready" {
		t.Fatal("the machine did not just go on")
	}
	a.Disconnect() // --force erases it at once, also while the node is away
	env.WaitState(key, id, "error")
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", map[string]any{"force": true}); r.Status != 202 {
		t.Fatalf("stop: %s", r)
	}
	env.WaitState(key, id, "archived")
}
