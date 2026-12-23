package server_test

import (
	"slices"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// A node short of space loses its copies of named saves last, and only of those
// the server can give back and nobody used for a week: first of what another node
// holds too, then of the one used longest ago, and no more than needed.
func TestEvictSavesForSpace(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{Name: "n1"})
	key := env.AdminKey
	set(t, env, `CREATE TRIGGER size AFTER UPDATE OF size_bytes ON snapshots WHEN NEW.size_bytes<>3<<30 BEGIN UPDATE snapshots SET size_bytes=3<<30 WHERE id=NEW.id; END`)
	ago := func(days int) int64 { return time.Now().AddDate(0, 0, -days).UnixMilli() }
	verified := func(id string) func() bool {
		return func() bool {
			var ok bool
			_ = env.S.DB.QueryRow(`SELECT verified_at IS NOT NULL FROM snapshots WHERE id=?`, id).Scan(&ok)
			return ok
		}
	}
	sandbox := func() string {
		id := createSandbox(t, env, key, map[string]any{"noEnv": true})
		env.WaitState(key, id, "ready")
		return id
	}
	save := func(id, name string, days int) (layer string) {
		t.Helper()
		if r := env.Do(key, "POST", "/api/v1/saved-snapshots", map[string]any{"sandboxId": id, "name": name}); r.Status != 202 {
			t.Fatalf("save: %s", r)
		}
		env.WaitFor(key, "/api/v1/saved-snapshots/"+name, "snapshot.status", 10*time.Second, "ready")
		_ = env.S.DB.QueryRow(`SELECT snapshot_id FROM saved_snapshots WHERE name=?`, name).Scan(&layer)
		env.Eventually(name+" verified", verified(layer))
		set(t, env, `UPDATE snapshots SET size_bytes=1 WHERE id=?`, layer)
		set(t, env, `UPDATE saved_snapshots SET updated_at=? WHERE name=?`, ago(days), name)
		return layer
	}
	layers := map[string]string{}
	for name, days := range map[string]int{"oldest": 30, "older": 20, "twice": 10} {
		id := sandbox()
		layers[name] = save(id, name, days)
		deleteSandbox(t, env, key, id)
	}
	// A stopped sandbox whose own save lies below its last disk.
	id := sandbox()
	layers["below"] = save(id, "below", 3)
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.WaitState(key, id, "archived")
	stop := head(env, id)
	env.Eventually("stop verified", verified(stop))
	set(t, env, `UPDATE snapshots SET size_bytes=1 WHERE id=?`, stop)
	layers["stopped"] = stop

	evict := func() {
		for _, l := range layers {
			env.S.ExpireBootGrants(n.ID, l)
		}
		env.S.EvictForSpace()
	}
	check := func(when string, want ...string) {
		t.Helper()
		var have []string
		for name, l := range layers {
			if n.HasSnapshot(l) {
				have = append(have, name)
			}
		}
		slices.Sort(have)
		if slices.Sort(want); !slices.Equal(have, want) {
			t.Fatalf("%s: the node holds %v, want %v", when, have, want)
		}
	}
	evict()
	check("room enough", "stopped", "below", "oldest", "older", "twice")

	other := env.StartNode(servertest.NodeOptions{Name: "n2"})
	set(t, env, `INSERT INTO snapshot_locations(snapshot_id,node_id) VALUES(?,?)`, layers["twice"], other.ID)
	n.SetCapacity(proto.Capacity{VCPU: 8, MemoryMiB: 16384, MaxSandboxes: 8, DiskShortGiB: 2})
	env.Eventually("the server knows", func() bool {
		r, err := env.S.NodeByID(n.ID)
		return err == nil && r.Info.Capacity.DiskShortGiB == 2
	})
	evict()
	check("stopped sandboxes first, not the save below", "below", "oldest", "older", "twice")
	evict()
	check("then what another node holds", "below", "oldest", "older")

	for what, q := range map[string][2]string{
		"not on the server": {`UPDATE snapshots SET uploaded_at=NULL WHERE id=?1`, `UPDATE snapshots SET uploaded_at=1 WHERE id=?1`},
		"not verified":      {`UPDATE snapshots SET verified_at=NULL WHERE id=?1`, `UPDATE snapshots SET verified_at=1 WHERE id=?1`},
		"saved lately":      {`UPDATE saved_snapshots SET updated_at=updated_at+24*864e5 WHERE snapshot_id=?1`, `UPDATE saved_snapshots SET updated_at=updated_at-24*864e5 WHERE snapshot_id=?1`},
	} {
		for _, l := range []string{layers["oldest"], layers["older"]} {
			set(t, env, q[0], l)
		}
		evict()
		check(what, "below", "oldest", "older")
		for _, l := range []string{layers["oldest"], layers["older"]} {
			set(t, env, q[1], l)
		}
	}

	// Used: a sandbox made from it, first lately, then long ago but still running.
	r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"from": "oldest", "noEnv": true, "placement": map[string]any{"node": other.ID}})
	user := r.Str("sandbox.id")
	if r.Status != 202 {
		t.Fatalf("deploy: %s", r)
	}
	env.WaitState(key, user, "ready")
	// The one with a user stays, the next one goes.
	set(t, env, `UPDATE sandboxes SET updated_at=? WHERE id=?`, ago(25), user)
	evict()
	check("a running sandbox builds on the oldest", "below", "oldest")
	set(t, env, `UPDATE sandboxes SET deleted_at=?, updated_at=? WHERE id=?`, ago(2), ago(2), user)
	evict()
	check("its sandbox was in use two days ago", "below", "oldest")
	set(t, env, `UPDATE sandboxes SET updated_at=? WHERE id=?`, ago(25), user)
	evict()
	check("nobody used it for a week", "below")

	// The clean-up after a day leaves saves alone.
	n.SetCapacity(proto.Capacity{VCPU: 8, MemoryMiB: 16384, MaxSandboxes: 8})
	set(t, env, `UPDATE sandboxes SET stopped_at=? WHERE id=?`, ago(3), id)
	env.S.EvictStoppedCopies()
	check("the timer", "below")

	// Its stopped sandbox is no longer on this node, so it does not keep the save.
	set(t, env, `UPDATE saved_snapshots SET updated_at=? WHERE name='below'`, ago(8))
	n.SetCapacity(proto.Capacity{VCPU: 8, MemoryMiB: 16384, MaxSandboxes: 8, DiskShortGiB: 2})
	env.Eventually("the node says so again", func() bool {
		r, err := env.S.NodeByID(n.ID)
		return err == nil && r.Info.Capacity.DiskShortGiB == 2
	})
	evict()
	check("the save of a stopped sandbox")
}
