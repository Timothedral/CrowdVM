package server_test

import (
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// The disk on a node is newer than the last save: what happens to the work in
// between when an answer, the node or the server gets lost.

// awayEnv: a sandbox on node a that was saved while it ran and worked on since,
// and a node b with room. save is the saved layer (its head). Nodes are given up
// after 100 ms, or never with keep.
func awayEnv(t *testing.T, o servertest.NodeOptions, keep ...bool) (env *servertest.Env, a, b *servertest.FakeNode, id, save string) {
	t.Helper()
	env = servertest.New(t, func(c *server.Config) {
		c.NodeLostGrace = 100 * time.Millisecond
		if len(keep) > 0 {
			c.NodeLostGrace = time.Hour
		}
	})
	o.Name = "a"
	a = env.StartNode(o)
	id = createSandbox(t, env, env.AdminKey, nil)
	env.WaitState(env.AdminKey, id, "ready")
	b = env.StartNode(servertest.NodeOptions{Name: "b"})
	env.Do(env.AdminKey, "POST", "/api/v1/saved-snapshots", map[string]any{"sandboxId": id, "name": "early"})
	env.WaitFor(env.AdminKey, "/api/v1/saved-snapshots/early", "snapshot.status", 5*time.Second, "ready")
	env.Eventually("the save is the head", func() bool { save = head(env, id); return save != "" })
	return env, a, b, id, save
}

func head(env *servertest.Env, id string) (h string) {
	_ = env.S.DB.QueryRow(`SELECT COALESCE(head_snapshot_id,'') FROM sandboxes WHERE id=?`, id).Scan(&h)
	return h
}

func TestUploadRecordsItsLayer(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		env, a, _, id, save := awayEnv(t, servertest.NodeOptions{})
		ref := proto.SnapshotRef{ID: "snap_unheard", SandboxID: id, ParentID: save, CreatedAt: time.Now().UTC()}
		if repeated { // stored before a crash, without a row
			if _, err := env.S.Blobs.Put("snapshot", ref.ID, strings.NewReader("data-"+ref.ID), "", nil); err != nil {
				t.Fatal(err)
			}
		}
		if st := nodePut(t, env, a, ref.ID, ref); st != 200 {
			t.Fatalf("PUT: %d", st)
		}
		if _, up, _, _ := snapRow(t, env, ref.ID); !up || head(env, id) != ref.ID {
			t.Fatalf("repeated=%v: the stored layer is not recorded", repeated)
		}
	}
}

// The database refuses the write that marks a layer as stored: no panic (in a
// background task it ends the server), and the node's next try marks it.
func TestFailedWriteOfAStoredLayer(t *testing.T) {
	env, a, _, id, save := awayEnv(t, servertest.NodeOptions{})
	ref := proto.SnapshotRef{ID: "snap_refused", SandboxID: id, ParentID: save, CreatedAt: time.Now().UTC()}
	refuse := func(on bool) {
		q := `DROP TRIGGER refuse`
		if on {
			q = `CREATE TRIGGER refuse BEFORE UPDATE OF uploaded_at ON snapshots BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`
		}
		if _, err := env.S.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	refuse(true)
	for range 2 { // the upload, and a retry that finds the blob
		if st := nodePut(t, env, a, ref.ID, ref); st != 500 {
			t.Fatalf("PUT with a failing database: %d", st)
		}
	}
	refuse(false)
	if st := nodePut(t, env, a, ref.ID, ref); st != 200 {
		t.Fatalf("PUT: %d", st)
	}
	if _, up, _, _ := snapRow(t, env, ref.ID); !up || head(env, id) != ref.ID {
		t.Fatal("the retried upload did not mark the layer as stored")
	}
	refuse(true)
	env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/stop", map[string]any{})
	env.WaitState(env.AdminKey, id, "archived")
}

func TestStopRecordsLayersItNeverHeardOf(t *testing.T) {
	env, a, b, id, save := awayEnv(t, servertest.NodeOptions{NoSnapshotReport: true})
	key := env.AdminKey
	a.HoldUploads()
	unheard, err := a.PeriodicSnapshot(id)
	if err != nil {
		t.Fatal(err)
	}
	stop := stopUntilArchived(t, env, key, id)
	if p, _, _, _ := snapRow(t, env, unheard); p != save {
		t.Fatalf("parent of the unheard layer: %q, want %s", p, save)
	}
	a.ReleaseUploads()
	env.Eventually("the stop is stored", func() bool { _, up, _, _ := snapRow(t, env, stop); return up })
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", map[string]any{"placement": map[string]any{"node": "b"}})
	env.WaitState(key, id, "ready")
	if !b.HasSnapshot(unheard) {
		t.Fatal("booted without the unheard layer")
	}
}

func TestHalfFinishedStopIsFinished(t *testing.T) {
	env, _, _, id, _ := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	stop := stopUntilArchived(t, env, key, id)
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET state='archiving' WHERE id=?`, id)
	env.S.ResumePendingStops()
	env.WaitState(key, id, "archived")
	if head(env, id) != stop {
		t.Fatal("the stop's layer is not the head")
	}
}

// The node died in a stop and came back with the machine off: the next attempt
// saves its disk. It used to ask for a live save first, and gave the stop up
// when that failed.
func TestStopGoesOnWithoutTheMachine(t *testing.T) {
	env, a, _, id, save := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	a.DieOnNext("POST /v1/vms/" + id + "/stop")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.Eventually("the node is gone", func() bool { return env.S.NodeConn(a.ID) == nil })
	a.SetVMState(id, proto.VMError, false, "qemu not running after node restart")
	for range 1000 {
		a.RefuseNext("POST /v1/vms/"+id+"/snapshot", 500, map[string]any{"error": "vm not running"})
	}
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.Eventually("the stop ends", func() bool {
		_, _ = env.S.DB.Exec(`UPDATE stops SET last_attempt_at=1 WHERE sandbox_id=?`, id)
		env.S.Reap()
		return env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.state") == "archived"
	})
	if h := head(env, id); h == save || h == "" {
		t.Fatal("the stop kept the old save, not the disk")
	}
}

// The node stopped the machine into the stop's layer, but died before it could
// answer, and again under the next attempt: the stop still ends with that layer.
func TestStopCutTwiceKeepsItsLayer(t *testing.T) {
	env, a, _, id, save := awayEnv(t, servertest.NodeOptions{}, true)
	key := env.AdminKey
	gone := func() bool { return env.S.NodeConn(a.ID) == nil }
	reap := func() {
		_, _ = env.S.DB.Exec(`UPDATE stops SET last_attempt_at=1 WHERE sandbox_id=?`, id)
		env.S.Reap()
	}
	a.DieOnNext("POST /v1/vms/" + id + "/stop")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.Eventually("the node is gone", gone)
	var layer string
	_ = env.S.DB.QueryRow(`SELECT snapshot_id FROM stops WHERE sandbox_id=?`, id).Scan(&layer)
	a.DropVM(id)
	a.AddLocalSnapshot(proto.SnapshotRef{ID: layer, SandboxID: id, ParentID: head(env, id), CreatedAt: time.Now().UTC()})
	a.DieOnNext("POST /v1/vms/" + id + "/snapshot")
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.Eventually("the node is gone again", func() bool { reap(); return gone() })
	env.Eventually("the sandbox does not count as running", func() bool {
		st := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.state")
		return st == "archiving" || st == "error"
	})
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.Eventually("the stop ends", func() bool {
		reap()
		return env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.state") == "archived"
	})
	if h := head(env, id); h != layer {
		t.Fatalf("head %s, want the stop's layer %s (save %s)", h, layer, save)
	}
}

func TestLostBootAnswerKeepsTheMachine(t *testing.T) {
	for _, used := range []bool{true, false} {
		env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{})
		key := env.AdminKey
		if used {
			env.S.Cfg.NodeLostGrace = time.Minute // after it the node is given up anyway
		} else {
			_, _ = env.S.DB.Exec(`UPDATE sandboxes SET extra=json_set(extra,'$.neverUp',json('true')) WHERE id=?`, id)
		}
		a.Disconnect()
		env.WaitState(key, id, "error")
		env.S.LoseBootAnswer(id)
		if !used {
			env.WaitState(key, id, "ready")
			continue
		}
		time.Sleep(300 * time.Millisecond)
		if r := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.error") != "node_offline" || bootsOf(b) != 0 {
			t.Fatalf("booted again over a used machine: %s", r)
		}
	}
}

// The node a boot was placed on drops while the boot still waits for the layer
// of the stop: it never had the disk.
func TestBootCutBeforeItStarted(t *testing.T) {
	env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	neverUp := func() (n int) {
		_ = env.S.DB.QueryRow(`SELECT COALESCE(json_extract(extra,'$.neverUp'),0) FROM sandboxes WHERE id=?`, id).Scan(&n)
		return n
	}
	if neverUp() != 0 {
		t.Fatal("still counts as never up although its guest answered")
	}
	a.HoldUploads()
	stopUntilArchived(t, env, key, id)
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", map[string]any{"placement": map[string]any{"node": "b"}})
	b.Disconnect()
	env.WaitState(key, id, "error")
	if neverUp() != 1 || bootsOf(b) != 0 {
		t.Fatalf("neverUp=%d after %d boots", neverUp(), bootsOf(b))
	}
}

func TestSaveAndForkNeverTakeTheOldSave(t *testing.T) {
	env, a, _, id, save := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	saveAs := func(name string) *servertest.Resp {
		return env.Do(key, "POST", "/api/v1/saved-snapshots", map[string]any{"sandboxId": id, "name": name})
	}
	a.RefuseNext("POST /v1/vms/"+id+"/snapshot", 500, map[string]any{"error": "disk busy"})
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/fork", nil); r.Status == 202 {
		env.WaitState(key, r.Str("sandbox.id"), "error")
	}
	a.Disconnect()
	env.WaitState(key, id, "error")
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET state='ready', error=NULL WHERE id=?`, id) // the server did not notice yet
	for _, r := range []*servertest.Resp{saveAs("late"), env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/fork", nil)} {
		if r.Status != 409 || r.Str("code") != "node_offline" {
			t.Fatalf("while the node is away: %s", r)
		}
	}
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", map[string]any{"force": true})
	env.WaitState(key, id, "archived")
	if r := saveAs("late"); r.Status != 202 || head(env, id) != save {
		t.Fatalf("after a forced stop the last save is the disk: %s", r)
	}
}

func TestForkThatNeverBooted(t *testing.T) {
	env, a, _, id, _ := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	a.RefuseNext("POST /v1/vms/"+id+"/snapshot", 500, map[string]any{"error": "disk busy"})
	r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/fork", nil)
	fork := r.Str("sandbox.id")
	env.WaitState(key, fork, "error")
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+fork+"/resume", nil); r.Status != 409 || r.Str("code") != "resume_failed" {
		t.Fatalf("resume of a fork without a disk: %s", r)
	}
}

// A machine that failed (its PC rebooted, qemu crashed) keeps its disk; a
// resume goes on from that, also when saving it fails at first.
func TestResumeOfFailedMachineKeepsItsWork(t *testing.T) {
	for _, reboot := range []bool{false, true} {
		env, a, b, id, save := awayEnv(t, servertest.NodeOptions{})
		key := env.AdminKey
		if reboot {
			env.S.Cfg.NodeLostGrace = time.Minute
			a.Disconnect()
			env.WaitState(key, id, "error")
			a.SetVMState(id, proto.VMError, false, "qemu not running after node restart (overlay kept)")
			if err := a.Connect(); err != nil {
				t.Fatal(err)
			}
			waitError(env, id, "machine_error")
		} else {
			a.SetVMState(id, proto.VMError, false, "qemu exited")
			env.WaitState(key, id, "error")
		}
		if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/fork", nil); r.Status != 409 {
			t.Fatalf("fork of a failed machine used its old save: %s", r)
		}
		a.RefuseNext("POST /v1/vms/"+id+"/stop", 500, map[string]any{"error": "disk busy"})
		if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status != 202 {
			t.Fatalf("resume: %s", r)
		}
		env.Eventually("the first save failed", func() bool {
			var s string
			_ = env.S.DB.QueryRow(`SELECT status FROM stops WHERE sandbox_id=?`, id).Scan(&s)
			return s == "failing"
		})
		_, _ = env.S.DB.Exec(`UPDATE stops SET last_attempt_at=1 WHERE sandbox_id=?`, id)
		env.WaitState(key, id, "ready")
		n := a
		if _, ok := a.VM(id); !ok {
			n = b
		}
		if sp, _ := n.Spec(id); sp.ParentID == save || sp.ParentID == "" {
			t.Fatalf("booted %q: the work since the save is gone", sp.ParentID)
		}
	}
}

// The machine failed and then its node went away: a resume waits for the node
// as it does for a machine that was still running.
func TestFailedMachineWaitsForItsNode(t *testing.T) {
	env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{})
	key := env.AdminKey
	env.S.Cfg.NodeLostGrace = time.Minute
	a.SetVMState(id, proto.VMError, false, "qemu exited")
	env.WaitState(key, id, "error")
	a.Disconnect()
	env.Eventually("the node is gone", func() bool { return env.S.NodeConn(a.ID) == nil })
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status != 409 || r.Str("code") != "node_offline" || bootsOf(b) != 0 {
		t.Fatalf("resume while the node is away: %s", r)
	}
}

func waitError(env *servertest.Env, id, prefix string) {
	env.T.Helper()
	env.Eventually(prefix, func() bool {
		return strings.HasPrefix(env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.error"), prefix)
	})
}

// The node was away and its daemon restarted, so it waited for the guest of
// the running machine again and gave up: "boot timeout" of a machine that was
// in use. Its disk stays, and a resume goes on from it.
func TestBootTimeoutAfterNodeReturnKeepsTheWork(t *testing.T) {
	for _, event := range []bool{false, true} { // told by the sweep of the reconnect, or by the failure event
		env, a, b, id, save := awayEnv(t, servertest.NodeOptions{})
		key := env.AdminKey
		env.S.Cfg.NodeLostGrace = time.Minute
		const msg = "boot timeout: guest agent not healthy after 3m0s"
		a.Disconnect()
		env.WaitState(key, id, "error")
		if event {
			a.SetVMState(id, proto.VMRunning, false, "")
		} else {
			a.SetVMState(id, proto.VMError, false, msg)
		}
		if err := a.Connect(); err != nil {
			t.Fatal(err)
		}
		if event {
			time.Sleep(200 * time.Millisecond)
			a.SetVMState(id, proto.VMError, false, msg)
		}
		waitError(env, id, "machine_error: boot timeout")
		if _, ok := a.VM(id); !ok || bootsOf(a) != 1 || bootsOf(b) != 0 {
			t.Fatalf("event=%v: the machine is gone: %v", event, a.Calls())
		}
		env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
		env.WaitState(key, id, "ready")
		if h := head(env, id); h == save || h == "" {
			t.Fatalf("event=%v: went back to the old save", event)
		}
	}
}

func bootsOf(n *servertest.FakeNode) (k int) {
	for _, c := range n.Calls() {
		if c == "POST /v1/vms" {
			k++
		}
	}
	return k
}
