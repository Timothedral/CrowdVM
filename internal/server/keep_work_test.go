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
// and a node b with room. save is the saved layer (its head).
func awayEnv(t *testing.T, o servertest.NodeOptions) (env *servertest.Env, a, b *servertest.FakeNode, id, save string) {
	t.Helper()
	env = servertest.New(t, func(c *server.Config) { c.NodeLostGrace = 100 * time.Millisecond })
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

func bootsOf(n *servertest.FakeNode) (k int) {
	for _, c := range n.Calls() {
		if c == "POST /v1/vms" {
			k++
		}
	}
	return k
}
