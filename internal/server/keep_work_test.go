package server_test

import (
	"fmt"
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
		if len(keep) > 0 && keep[0] {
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
	works := failWrites(env, `UPDATE OF uploaded_at ON snapshots`)
	for range 2 { // the upload, and a retry that finds the blob
		if st := nodePut(t, env, a, ref.ID, ref); st != 500 {
			t.Fatalf("PUT with a failing database: %d", st)
		}
	}
	works()
	if st := nodePut(t, env, a, ref.ID, ref); st != 200 {
		t.Fatalf("PUT: %d", st)
	}
	if _, up, _, _ := snapRow(t, env, ref.ID); !up || head(env, id) != ref.ID {
		t.Fatal("the retried upload did not mark the layer as stored")
	}
	failWrites(env, `UPDATE OF uploaded_at ON snapshots`)
	env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/stop", map[string]any{})
	env.WaitState(env.AdminKey, id, "archived")
}

// failWrites makes the database refuse these writes until works is called.
func failWrites(env *servertest.Env, which string) (works func()) {
	env.T.Helper()
	exec := func(q string) {
		if _, err := env.S.DB.Exec(q); err != nil {
			env.T.Fatal(err)
		}
	}
	name := fmt.Sprintf("refuse%x", which) // one for each kind of write
	exec(`CREATE TRIGGER ` + name + ` BEFORE ` + which + ` BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`)
	return func() { exec(`DROP TRIGGER ` + name) }
}

func stopStatus(env *servertest.Env, id string) (status, layer string) {
	_ = env.S.DB.QueryRow(`SELECT status,COALESCE(snapshot_id,'') FROM stops WHERE sandbox_id=?`, id).Scan(&status, &layer)
	return status, layer
}

// retryStop runs the next attempt of the stop now, without the backoff.
func retryStop(env *servertest.Env, id string) {
	_, _ = env.S.DB.Exec(`UPDATE stops SET last_attempt_at=1 WHERE sandbox_id=?`, id)
	env.S.Reap()
}

func waitStopped(env *servertest.Env, id string) {
	env.T.Helper()
	env.Eventually("the stop ends", func() bool {
		retryStop(env, id)
		return env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.state") == "archived"
	})
}

// failStop stops id; its first attempt fails and leaves it "archiving" with the
// machine still there.
func failStop(env *servertest.Env, a *servertest.FakeNode, id string) (layer string) {
	env.T.Helper()
	a.RefuseNext("POST /v1/vms/"+id+"/stop", 500, map[string]any{"error": "link died"})
	a.RefuseNext("GET /v1/vms/"+id+"/guest/health", 500, map[string]any{"error": "link died"})
	env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.Eventually("the first attempt failed", func() bool {
		var st string
		st, layer = stopStatus(env, id)
		return st == "failing" && layer != ""
	})
	return layer
}

// The stop's layer cannot be recorded: the stop is not over, or the next resume
// would start from the old save.
func TestStopWaitsUntilItsLayerIsRecorded(t *testing.T) {
	for _, which := range []string{`INSERT ON snapshots WHEN NEW.kind='stop'`, `UPDATE OF head_snapshot_id ON sandboxes`} {
		env, a, _, id, _ := awayEnv(t, servertest.NodeOptions{}, true)
		a.HoldUploads() // an upload would record it too
		works := failWrites(env, which)
		env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
		var layer string
		env.Eventually("the first attempt ended", func() bool {
			var st string
			st, layer = stopStatus(env, id)
			return st == "failing" || st == "completed"
		})
		works()
		waitStopped(env, id)
		if h := head(env, id); h != layer {
			t.Fatalf("%s: head %s, want the stop's layer %s", which, h, layer)
		}
	}
}

// The last write of a stop fails: the next attempt makes up for it.
func TestStopWithoutItsLastWriteEnds(t *testing.T) {
	env, _, _, id, _ := awayEnv(t, servertest.NodeOptions{}, true)
	works := failWrites(env, `UPDATE OF state ON sandboxes WHEN NEW.state='archived'`)
	env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.Eventually("completed", func() bool { st, _ := stopStatus(env, id); return st == "completed" })
	works()
	waitStopped(env, id)
}

// The server's drive is full while the node stops the machine: nothing of the
// first attempt is written. With room again the stop ends with the layer,
// also by force.
func TestStopOnAFullDriveKeepsItsLayer(t *testing.T) {
	for _, force := range []bool{false, true} {
		env, a, _, id, save := awayEnv(t, servertest.NodeOptions{}, true)
		key := env.AdminKey
		a.HoldUploads()
		var works []func()
		for _, which := range []string{`INSERT ON snapshots WHEN NEW.kind='stop'`, `UPDATE ON stops`, `UPDATE OF state ON sandboxes WHEN OLD.state='archiving'`} {
			works = append(works, failWrites(env, which))
		}
		env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
		env.Eventually("the node stopped the machine", func() bool { _, ok := a.VM(id); return !ok })
		for _, f := range works {
			f()
		}
		if force {
			env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", map[string]any{"force": true})
		}
		env.WaitState(key, id, "archived")
		if h := head(env, id); h == save || !a.HasSnapshot(h) {
			t.Fatalf("force=%v: head %s, the old save is %s", force, h, save)
		}
	}
}

// The stop's layer is on the node, but the node cannot say so at first.
func TestStopAsksForItsLayerAgain(t *testing.T) {
	env, a, _, id, save := awayEnv(t, servertest.NodeOptions{}, true)
	layer := failStop(env, a, id)
	a.AddLocalSnapshot(proto.SnapshotRef{ID: layer, SandboxID: id, ParentID: save, CreatedAt: time.Now().UTC()})
	a.RefuseNext("GET /v1/snapshots", 500, map[string]any{"error": "busy"})
	a.DropVM(id)
	waitStopped(env, id)
	if h := head(env, id); h != layer {
		t.Fatalf("head %s, want the stop's layer %s (save %s)", h, layer, save)
	}
}

// A resume cancels a failing stop because the machine runs. The stop's next
// attempt, due while the node is asked, must not take the machine down.
func TestResumeHoldsTheRetryOfTheStop(t *testing.T) {
	env, a, _, id, _ := awayEnv(t, servertest.NodeOptions{}, true)
	failStop(env, a, id)
	stopping, resumed := make(chan struct{}), make(chan struct{})
	a.During("POST /v1/vms/"+id+"/stop", func() { close(stopping); <-resumed })
	a.During("GET /v1/vms/"+id, func() {
		retryStop(env, id)
		select {
		case <-stopping:
		case <-time.After(300 * time.Millisecond):
		}
	})
	r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	close(resumed)
	if _, ok := a.VM(id); !ok || r.Get("stopCancelled") != true {
		t.Fatalf("machine there: %v; %s", ok, r)
	}
}

// The stop ends just before a resume leaves its note for it, or the server dies
// between the stop and the start: the sandbox starts all the same.
func TestResumeAsTheStopEnds(t *testing.T) {
	env, a, _, id, _ := awayEnv(t, servertest.NodeOptions{}, true)
	key := env.AdminKey
	failStop(env, a, id)
	a.DropVM(id)
	if _, err := env.S.DB.Exec(`CREATE TRIGGER ended AFTER UPDATE OF extra ON sandboxes WHEN json_extract(NEW.extra,'$.resumeAfterStop') AND NEW.state='archiving'
		BEGIN UPDATE sandboxes SET state='archived' WHERE id=NEW.id; END`); err != nil {
		t.Fatal(err)
	}
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	env.WaitState(key, id, "ready")

	stopUntilArchived(t, env, key, id)
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET extra=json_set(extra,'$.resumeAfterStop',json('true')) WHERE id=?`, id)
	env.S.ResumePendingStops()
	env.WaitState(key, id, "ready")
}

// A client that waits for a start gives up on "archived", which a resume of a
// failed machine passes through: it must not be shown.
func TestResumeOfFailedMachineNeverShowsArchived(t *testing.T) {
	env, a, _, id, _ := awayEnv(t, servertest.NodeOptions{}, true)
	key := env.AdminKey
	noted := func() (n int) {
		_ = env.S.DB.QueryRow(`SELECT COUNT(*) FROM sandboxes WHERE id=? AND json_extract(extra,'$.resumeAfterStop')`, id).Scan(&n)
		return n
	}
	if _, err := env.S.DB.Exec(`CREATE TABLE shown(state); CREATE TRIGGER shows AFTER UPDATE ON sandboxes
		WHEN NEW.state='archived' AND json_extract(NEW.extra,'$.resumeAfterStop') IS NULL BEGIN INSERT INTO shown VALUES(NEW.state); END`); err != nil {
		t.Fatal(err)
	}
	a.During("POST /v1/vms/"+id+"/stop", func() { // a real node takes longer than the resume
		for i := 0; i < 500 && noted() == 0; i++ {
			time.Sleep(10 * time.Millisecond)
		}
	})
	a.SetVMState(id, proto.VMError, false, "qemu exited")
	env.WaitState(key, id, "error")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	env.WaitState(key, id, "ready")
	var n int
	_ = env.S.DB.QueryRow(`SELECT COUNT(*) FROM shown`).Scan(&n)
	stopUntilArchived(t, env, key, id)
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET extra=json_set(extra,'$.resumeAfterStop',json('true')) WHERE id=?`, id)
	if st := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.state"); n != 0 || st != "archiving" {
		t.Fatalf("archived without the note of the resume: %d times; with it shown as %s", n, st)
	}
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
	waitStopped(env, id)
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
	a.DieOnNext("POST /v1/vms/" + id + "/stop")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.Eventually("the node is gone", gone)
	var layer string
	_ = env.S.DB.QueryRow(`SELECT snapshot_id FROM stops WHERE sandbox_id=?`, id).Scan(&layer)
	a.DropVM(id)
	a.AddLocalSnapshot(proto.SnapshotRef{ID: layer, SandboxID: id, ParentID: head(env, id), CreatedAt: time.Now().UTC()})
	// Not only gone(): the server may not have listed the node yet.
	saves := func() int { return strings.Count(strings.Join(a.Calls(), "\n"), "POST /v1/vms/"+id+"/snapshot") }
	before := saves()
	a.DieOnNext("POST /v1/vms/" + id + "/snapshot")
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.Eventually("the node is gone again", func() bool { retryStop(env, id); return saves() > before && gone() })
	env.Eventually("the sandbox does not count as running", func() bool {
		st := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.state")
		return st == "archiving" || st == "error"
	})
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	waitStopped(env, id)
	if h := head(env, id); h != layer {
		t.Fatalf("head %s, want the stop's layer %s (save %s)", h, layer, save)
	}
}

func TestLostBootAnswerKeepsTheMachine(t *testing.T) {
	for _, used := range []bool{true, false} {
		// No report of the node may say that it is used after all.
		env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{HeartbeatInterval: time.Hour}, true)
		key := env.AdminKey
		if !used {
			_, _ = env.S.DB.Exec(`UPDATE sandboxes SET extra=json_set(extra,'$.neverUp',json('true')) WHERE id=?`, id)
		}
		a.Disconnect()
		env.WaitState(key, id, "error")
		env.S.LoseBootAnswer(id)
		if !used {
			env.Eventually("it starts on b", func() bool { return bootsOf(b) == 1 })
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
	env, a, _, id, save := awayEnv(t, servertest.NodeOptions{}, true)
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
		env, a, b, id, save := awayEnv(t, servertest.NodeOptions{}, true)
		key := env.AdminKey
		if reboot {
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
	env, a, b, id, _ := awayEnv(t, servertest.NodeOptions{}, true)
	key := env.AdminKey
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
		env, a, b, id, save := awayEnv(t, servertest.NodeOptions{}, true)
		key := env.AdminKey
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

// The node dropped during the first boot and came back with the machine up: it
// counts as booted, and a resume after a failure saves its disk first.
func TestFirstBootEndsWhileTheNodeIsAway(t *testing.T) {
	env := servertest.New(t, func(c *server.Config) { c.NodeLostGrace = time.Hour })
	a := env.StartNode(servertest.NodeOptions{Name: "a", BootDelay: time.Hour})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.Eventually("booting", func() bool { _, ok := a.VM(id); return ok })
	a.Disconnect()
	env.WaitState(key, id, "error")
	a.SetVMState(id, proto.VMRunning, true, "")
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.WaitState(key, id, "ready")
	a.SetVMState(id, proto.VMError, false, "qemu exited")
	env.WaitState(key, id, "error")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	env.Eventually("its disk is saved", func() bool { return a.Called("POST /v1/vms/" + id + "/stop") })
}

// The node comes back with the machine, and somebody works in it, just as a
// resume that read the sandbox before starts it again: the machine stays.
func TestResumeAsTheMachineComesBack(t *testing.T) {
	env, a, _, id, _ := awayEnv(t, servertest.NodeOptions{HeartbeatInterval: time.Hour}, true)
	if _, err := env.S.DB.Exec(`INSERT INTO stops(id,sandbox_id,status,requested_at,last_attempt_at) VALUES('stop_old',?1,'failing',?2,?2);
		UPDATE sandboxes SET stop_id='stop_old', state='error', error='node_offline', extra=json_set(extra,'$.neverUp',json('true')) WHERE id=?1;
		CREATE TRIGGER back AFTER UPDATE ON stops WHEN NEW.status='superseded' BEGIN UPDATE sandboxes SET state='ready', error=NULL WHERE id=NEW.sandbox_id; END`, id, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	time.Sleep(100 * time.Millisecond)
	if _, ok := a.VM(id); !ok || bootsOf(a) != 1 || r.Str("code") != "sandbox_resuming" {
		t.Fatalf("machine there: %v, %d boots; %s", ok, bootsOf(a), r)
	}
}
