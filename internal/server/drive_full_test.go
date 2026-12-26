package server_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

// A sandbox that its node paused for a full drive says so everywhere, calls into
// it are answered at once, and it recovers by itself.
func TestPausedSandboxSaysWhy(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{Name: "attic"})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	n.SetPaused(id, proto.PausedDiskFull)
	r := env.WaitFor(key, "/api/v1/sandboxes/"+id, "sandbox.healthReason", 5*time.Second, proto.PausedDiskFull)
	if m := r.Str("sandbox.statusMessage"); r.Str("sandbox.state") != "ready" || !strings.Contains(m, "attic is nearly full") {
		t.Fatalf("sandbox: %s", r)
	}
	start := time.Now()
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/commands", map[string]any{"command": "true"}); r.Status != 409 || r.Code() != "sandbox_paused" ||
		!strings.Contains(r.Str("error.message"), "attic is nearly full") || time.Since(start) > 2*time.Second {
		t.Fatalf("exec: %s", r)
	}
	for _, kind := range []string{proto.PausedDiskFull, "node_drive_full"} { // for the sandbox's owner and for the node's
		var k int
		_ = env.S.DB.QueryRow(`SELECT COUNT(*) FROM notices WHERE kind=? AND message LIKE '%attic%'`, kind).Scan(&k)
		if k != 1 {
			t.Errorf("%d notices of kind %s", k, kind)
		}
	}
	n.SetPaused(id, "")
	env.WaitFor(key, "/api/v1/sandboxes/"+id, "sandbox.health", 5*time.Second, "ok")
	env.Eventually("calls get through again", func() bool { // a heartbeat from before may still say paused
		return env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/commands", map[string]any{"command": "true"}).Code() != "sandbox_paused"
	})
}

// A call that was on its way when the node paused the sandbox is answered soon
// too, not when its connection times out.
func TestCallOnItsWayWhenPaused(t *testing.T) {
	env := servertest.New(t)
	var n *servertest.FakeNode
	n = env.StartNode(servertest.NodeOptions{Name: "attic", Guest: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/v1/commands" {
			n.SetPaused(r.Header.Get("X-Sandbox-Id"), proto.PausedDiskFull)
			<-r.Context().Done()
		}
	})})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	start := time.Now()
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/commands", map[string]any{"command": "true"}); r.Status != 409 || r.Code() != "sandbox_paused" ||
		!strings.Contains(r.Str("error.message"), "attic is nearly full") || !strings.Contains(r.Str("error.message"), "may still run") {
		t.Fatalf("exec: %s", r)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("answered after %s", d)
	}
}

// A paused machine that dies does not go on by itself: the sandbox says so.
func TestPausedSandboxThatDies(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{Name: "attic"})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	n.SetPaused(id, proto.PausedDiskFull)
	env.WaitFor(key, "/api/v1/sandboxes/"+id, "sandbox.healthReason", 5*time.Second, proto.PausedDiskFull)
	n.SetVMState(id, proto.VMError, false, "qemu exited")
	env.WaitState(key, id, "error")
	env.Eventually("the reason is gone", func() bool {
		r := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil)
		return r.Str("sandbox.healthReason") == "" && !strings.Contains(r.Str("sandbox.statusMessage"), "nearly full")
	})
}

// Its node went away and came back while the sandbox was paused: it must not
// stay node_offline until there is room.
func TestPausedSandboxOnANodeThatReturns(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{Name: "attic"})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	n.Disconnect()
	env.WaitState(key, id, "error")
	n.SetPaused(id, proto.PausedDiskFull)
	if err := n.Connect(); err != nil {
		t.Fatal(err)
	}
	r := env.WaitFor(key, "/api/v1/sandboxes/"+id, "sandbox.healthReason", 5*time.Second, proto.PausedDiskFull)
	if r.Str("sandbox.state") != "ready" || r.Str("sandbox.error") != "" {
		t.Fatalf("sandbox: %s", r)
	}
	runs := func() (k int) {
		_ = env.S.DB.QueryRow(`SELECT COUNT(*) FROM sandbox_runs WHERE sandbox_id=? AND ended_at IS NULL`, id).Scan(&k)
		return k
	}
	if runs() != 0 {
		t.Fatal("metered while paused")
	}
	n.SetPaused(id, "")
	env.WaitFor(key, "/api/v1/sandboxes/"+id, "sandbox.health", 5*time.Second, "ok")
	env.Eventually("metered again", func() bool { return runs() == 1 })
}

// A pause that ends the moment it is reported: the meter runs again, and is not
// left paused by the slower of the two reports.
func TestPauseThatEndsAtOnceIsMetered(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{Name: "attic"})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	count := func(q string) (k int) {
		_ = env.S.DB.QueryRow(q, id).Scan(&k)
		return k
	}
	for i := range 40 {
		go n.SetPaused(id, proto.PausedDiskFull)
		for deadline := time.Now().Add(servertest.WaitTimeout); n.Paused(id) == "" || count(`SELECT COUNT(*) FROM sandboxes WHERE id=? AND health='degraded'`) == 0; {
			if time.Now().After(deadline) {
				t.Fatal("never paused")
			}
		}
		n.SetPaused(id, "")
		env.WaitFor(key, "/api/v1/sandboxes/"+id, "sandbox.health", 5*time.Second, "ok")
		for deadline := time.Now().Add(5 * time.Second); count(`SELECT COUNT(*) FROM sandbox_runs WHERE sandbox_id=? AND ended_at IS NULL`) != 1; {
			if time.Now().After(deadline) {
				t.Fatalf("round %d: not metered after the pause ended", i)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// The same while the sandbox boots: the pause is reported just before the
// report that makes it ready.
func TestPauseThatEndsAtBootIsMetered(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{Name: "attic"})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	count := func(q string) (k int) {
		_ = env.S.DB.QueryRow(q, id).Scan(&k)
		return k
	}
	for i := range 40 {
		if _, err := env.S.DB.Exec(`UPDATE sandboxes SET state='provisioned' WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		go n.SetPaused(id, proto.PausedDiskFull)
		for deadline := time.Now().Add(servertest.WaitTimeout); n.Paused(id) == "" || count(`SELECT COUNT(*) FROM sandboxes WHERE id=? AND health='degraded'`) == 0; {
			if time.Now().After(deadline) {
				t.Fatal("never paused")
			}
		}
		n.SetPaused(id, "")
		env.WaitState(key, id, "ready")
		for deadline := time.Now().Add(5 * time.Second); count(`SELECT COUNT(*) FROM sandbox_runs WHERE sandbox_id=? AND ended_at IS NULL`) != 1; {
			if time.Now().After(deadline) {
				t.Fatalf("round %d: not metered after the pause ended", i)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// The database refuses one write of a stop (a full drive): the stop is tried
// again and ends with the newest disk, never with an older save.
func TestStopSurvivesFailedWrites(t *testing.T) {
	for name, writes := range map[string][]string{
		"layer": {`INSERT ON snapshots`},
		"head":  {`UPDATE OF head_snapshot_id ON sandboxes`},
		"end":   {`UPDATE OF stopped_at ON sandboxes`},
		"all":   {`UPDATE ON stops`, `INSERT ON snapshots`, `UPDATE ON sandboxes`},
	} {
		t.Run(name, func(t *testing.T) {
			env, a, _, id, save := awayEnv(t, servertest.NodeOptions{})
			env.Eventually("degraded", func() bool { // no save before the stop, which would be refused first
				a.SetVMState(id, proto.VMRunning, false, "")
				return env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.health") == "degraded"
			})
			exec := func(sql string) {
				t.Helper()
				if _, err := env.S.DB.Exec(sql); err != nil {
					t.Fatal(err)
				}
			}
			for i, w := range writes {
				// Once the stop is on its way: a request that cannot be stored is an error to its caller.
				exec(fmt.Sprintf(`CREATE TRIGGER refuse%d BEFORE %s WHEN EXISTS (SELECT 1 FROM sandboxes WHERE state='archiving') BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`, i, w))
			}
			if r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/stop", nil); r.Status != 202 {
				t.Fatalf("stop: %s", r)
			}
			env.Eventually("the node stopped it", func() bool { _, ok := a.VM(id); return !ok })
			time.Sleep(300 * time.Millisecond)
			if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") == "archived" {
				t.Fatalf("stopped although the database does not know its newest disk: %s", r)
			}
			for i := range writes {
				exec(fmt.Sprintf(`DROP TRIGGER refuse%d`, i))
			}
			env.WaitFor(env.AdminKey, "/api/v1/sandboxes/"+id, "sandbox.state", 15*time.Second, "archived")
			h := head(env, id)
			var kind string
			_ = env.S.DB.QueryRow(`SELECT kind FROM snapshots WHERE id=?`, h).Scan(&kind)
			if h == save || kind != "stop" {
				t.Fatalf("the stop ended with %s (%s), the older save is %s", h, kind, save)
			}
		})
	}
}

// Under a full drive a node's copies of stopped sandboxes go before their time,
// the longest stopped first and no more than needed; other nodes keep theirs.
func TestEvictForSpace(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{Name: "n1"})
	key := env.AdminKey
	// Whatever the fake node reports: a layer holds 3 GiB.
	if _, err := env.S.DB.Exec(`CREATE TRIGGER size AFTER UPDATE OF size_bytes ON snapshots WHEN NEW.size_bytes<>3<<30 BEGIN UPDATE snapshots SET size_bytes=3<<30 WHERE id=NEW.id; END`); err != nil {
		t.Fatal(err)
	}
	var heads []string
	for i := range 2 {
		id := createSandbox(t, env, key, map[string]any{"noEnv": true})
		env.WaitState(key, id, "ready")
		env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
		env.WaitState(key, id, "archived")
		env.Eventually("stored", func() bool {
			var ok bool
			_ = env.S.DB.QueryRow(`SELECT verified_at IS NOT NULL FROM snapshots WHERE id=?`, head(env, id)).Scan(&ok)
			return ok
		})
		if _, err := env.S.DB.Exec(`UPDATE snapshots SET size_bytes=1 WHERE id=?`, head(env, id)); err != nil {
			t.Fatal(err)
		}
		if _, err := env.S.DB.Exec(`UPDATE sandboxes SET stopped_at=stopped_at-? WHERE id=?`, 60000*(1-i), id); err != nil {
			t.Fatal(err)
		}
		env.S.ExpireBootGrants(n.ID, head(env, id))
		heads = append(heads, head(env, id))
	}
	env.S.EvictForSpace()
	if !n.HasSnapshot(heads[0]) {
		t.Fatal("erased although the drive has room")
	}
	c := proto.Capacity{VCPU: 8, MemoryMiB: 16384, DiskGiB: 0, MaxSandboxes: 8, DiskShortGiB: 2}
	n.SetCapacity(c)
	env.Eventually("the server knows", func() bool {
		r, err := env.S.NodeByID(n.ID)
		return err == nil && r.Info.Capacity.DiskShortGiB == 2
	})
	env.S.EvictForSpace()
	if n.HasSnapshot(heads[0]) || !n.HasSnapshot(heads[1]) {
		t.Fatalf("copies left: older %v (want none), newer %v (want kept)", n.HasSnapshot(heads[0]), n.HasSnapshot(heads[1]))
	}
}

// Where a sandbox could start nowhere else, its copy stays: it could not resume
// on a node short of space without it.
func TestEvictForSpaceKeepsAResumePossible(t *testing.T) {
	for _, other := range []bool{false, true} {
		env := servertest.New(t)
		n := env.StartNode(servertest.NodeOptions{Name: "n1"})
		key := env.AdminKey
		id := createSandbox(t, env, key, map[string]any{"noEnv": true})
		env.WaitState(key, id, "ready")
		env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
		env.WaitState(key, id, "archived")
		env.Eventually("stored", func() bool {
			var ok bool
			_ = env.S.DB.QueryRow(`SELECT verified_at IS NOT NULL FROM snapshots WHERE id=?`, head(env, id)).Scan(&ok)
			return ok
		})
		env.S.ExpireBootGrants(n.ID, head(env, id))
		if other {
			env.StartNode(servertest.NodeOptions{Name: "n2"})
		}
		n.SetCapacity(proto.Capacity{VCPU: 8, MemoryMiB: 16384, MaxSandboxes: 8, DiskShortGiB: 2, ResumeDiskGiB: 1 << 20})
		env.S.EvictForSpace()
		if kept := n.HasSnapshot(head(env, id)); kept == other {
			t.Fatalf("another node has room: %v, copy kept: %v", other, kept)
		}
		if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status >= 300 {
			t.Fatalf("resume: %s", r)
		}
		env.WaitState(key, id, "ready")
	}
}

// The server has no room for a save: it waits, it does not fail.
func TestSaveWaitsForRoomOnTheServer(t *testing.T) {
	env := servertest.New(t)
	env.StartNode(servertest.NodeOptions{NoUpload: true, SnapshotUploadError: "upload snapshot x: http 507: server blob store is full: 0.50 GiB free"})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	if r := env.Do(key, "POST", "/api/v1/saved-snapshots", map[string]any{"sandboxId": id, "name": "big"}); r.Status != 202 {
		t.Fatalf("save: %s", r)
	}
	env.Eventually("the administrator is told", func() bool {
		var k int
		_ = env.S.DB.QueryRow(`SELECT COUNT(*) FROM notices WHERE kind='server_drive_full'`).Scan(&k)
		return k == 1
	})
	if r := env.Do(key, "GET", "/api/v1/saved-snapshots/big", nil); r.Str("snapshot.status") != "saving" {
		t.Fatalf("save: %s", r)
	}
}

// smallServerDrive: less free than periodic layers leave, more than 1 GiB.
func smallServerDrive(t *testing.T) (*servertest.Env, *servertest.FakeNode, string) {
	t.Helper()
	old := store.DiskSpace
	t.Cleanup(func() { store.DiskSpace = old }) // after the server's own end
	store.DiskSpace = func(string) (uint64, uint64, error) { return 5 << 30, 200 << 30, nil }
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{})
	id := createSandbox(t, env, env.AdminKey, nil)
	env.WaitState(env.AdminKey, id, "ready")
	return env, n, id
}

// waitingLayer takes a periodic layer, which the server has no room for.
func waitingLayer(t *testing.T, env *servertest.Env, n *servertest.FakeNode, id string) string {
	t.Helper()
	l, err := n.PeriodicSnapshot(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.S.Blobs.Stat(store.BlobSnapshot, l); !errors.Is(err, store.ErrBlobNotFound) {
		t.Fatalf("a periodic layer took the room kept for stops and saves: %v", err)
	}
	return l
}

func stored(env *servertest.Env, id string) func() bool {
	return func() bool { _, up, _, _ := snapRowMaybe(env, id); return up }
}

// A stop and a named save are stored where a periodic layer has to wait.
func TestStopsAndSavesUseTheServersReserve(t *testing.T) {
	env, n, id := smallServerDrive(t)
	key := env.AdminKey
	if r := env.Do(key, "POST", "/api/v1/saved-snapshots", map[string]any{"sandboxId": id, "name": "tpl"}); r.Status != 202 {
		t.Fatalf("save: %s", r)
	}
	env.WaitFor(key, "/api/v1/saved-snapshots/tpl", "snapshot.status", 5*time.Second, "ready")
	waitingLayer(t, env, n, id)
	other := createSandbox(t, env, key, nil)
	env.WaitState(key, other, "ready")
	env.Do(key, "POST", "/api/v1/sandboxes/"+other+"/stop", nil)
	env.WaitState(key, other, "archived")
	env.Eventually("the stop is stored", stored(env, head(env, other)))
}

// A layer that had to wait is stored once a stop builds on it, or the stop's own
// layer would be of no use on the server.
func TestStopBringsItsWaitingLayer(t *testing.T) {
	env, n, id := smallServerDrive(t)
	first := waitingLayer(t, env, n, id)
	second := waitingLayer(t, env, n, id)
	env.S.UploadStranded()
	time.Sleep(200 * time.Millisecond)
	if stored(env, first)() || stored(env, second)() {
		t.Fatal("stored although nothing needs it yet")
	}
	env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.WaitState(env.AdminKey, id, "archived")
	hourAgo(env, id)
	env.S.UploadStranded()
	for _, l := range []string{first, second, head(env, id)} {
		env.Eventually(l+" stored", stored(env, l))
	}
}

// A disk that does not fit below the limit a node's owner set is not downloaded
// there: every sandbox on the node would be left without space.
func TestDownloadHasToFitBelowTheLimit(t *testing.T) {
	env := servertest.New(t)
	a := env.StartNode(servertest.NodeOptions{Name: "a"})
	key := env.AdminKey
	id := createSandbox(t, env, key, map[string]any{"noEnv": true})
	env.WaitState(key, id, "ready")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.WaitState(key, id, "archived")
	env.Eventually("stored", stored(env, head(env, id)))
	if _, err := env.S.DB.Exec(`UPDATE snapshots SET size_bytes=35<<30 WHERE id=?`, head(env, id)); err != nil {
		t.Fatal(err)
	}
	a.Disconnect()
	env.StartNode(servertest.NodeOptions{Name: "b"}).SetDisk(34, 60)
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status != 202 {
		t.Fatalf("resume: %s", r)
	}
	env.Eventually("the reason is shown", func() bool {
		return strings.Contains(env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.statusMessage"),
			"b would have to download 35.0 GiB of its disk and has 26 GiB left below its disk limit")
	})
	env.StartNode(servertest.NodeOptions{Name: "c"}).SetDisk(24, 60)
	env.WaitState(key, id, "ready")
}

// Its machine is lost and it starts on another node: the layer that had to wait
// is what that boot needs.
func TestBootBringsItsWaitingLayer(t *testing.T) {
	env, a, id := smallServerDrive(t)
	key := env.AdminKey
	b := env.StartNode(servertest.NodeOptions{Name: "b"})
	l := waitingLayer(t, env, a, id)
	a.SetVMState(id, proto.VMError, false, "qemu exited")
	env.WaitState(key, id, "error")
	a.DropVM(id)
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", map[string]any{"placement": map[string]any{"node": "b"}}); r.Status != 202 {
		t.Fatalf("resume: %s", r)
	}
	env.WaitFor(key, "/api/v1/sandboxes/"+id, "sandbox.state", 15*time.Second, "ready")
	if !stored(env, l)() || !b.HasSnapshot(l) {
		t.Fatalf("booted without %s", l)
	}
}

// The files of a node's owner leave little room for the moment: a create waits
// for it, as it does while other sandboxes use the room.
func TestCreateWaitsForAShortDrive(t *testing.T) {
	env := servertest.New(t)
	env.StartNode(servertest.NodeOptions{}).SetDisk(8, 12)
	if r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes", map[string]any{}); r.Status != 202 {
		t.Fatalf("create: %s", r)
	}
}
