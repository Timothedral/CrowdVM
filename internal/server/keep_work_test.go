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
