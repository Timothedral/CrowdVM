package server_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// lazyStop starts a sandbox on node a, stops it and returns it with its head.
func lazyStop(t *testing.T, env *servertest.Env) (id, head string) {
	t.Helper()
	id = createSandbox(t, env, env.AdminKey, map[string]any{"placement": map[string]any{"node": "a"}})
	env.WaitState(env.AdminKey, id, "ready")
	return id, stopUntilArchived(t, env, env.AdminKey, id)
}

func isStored(env *servertest.Env, layer string) bool {
	_, up, _, _ := snapRowMaybe(env, layer)
	return up
}

// hourAgo moves a stop out of the time in which its disk rests on the node.
func hourAgo(env *servertest.Env, id string) {
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET stopped_at=stopped_at-? WHERE id=?`, server.StopUploadDelay.Milliseconds(), id)
}

// The disk of a stop (its pre-flight save and its own layer) stays on the node
// for an hour, over a restart of the node or the server and a resume there.
// Then it goes up, the lowest layer first, without what later layers merged away.
func TestStoppedDiskRestsOnItsNode(t *testing.T) {
	env, a, _ := twoNodes(t, servertest.NodeOptions{UploadOnRequest: true})
	key := env.AdminKey
	quiet := func(when string) {
		t.Helper()
		env.S.UploadStranded()
		if r := a.UploadRequests(); len(r) != 0 {
			t.Fatalf("%s: asked for %v", when, r)
		}
	}
	id, first := lazyStop(t, env)
	r := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil)
	if r.Str("sandbox.stop.status") != "completed" || r.Str("sandbox.lastSnapshotStatus") != "queued" || r.Get("sandbox.snapshotAvailable") != false {
		t.Fatalf("after the stop: %s", r)
	}
	quiet("just stopped")
	if err := a.Restart(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // what the server asks a node for when it connects
	quiet("the node restarted")
	restartServer(t, env, nil)
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	quiet("the server restarted")

	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	env.WaitState(key, id, "ready")
	hourAgo(env, id) // it runs: that does not count
	quiet("resumed there")
	a.MergeNextSnapshot(id) // the next pre-flight save takes the first stop's layer in
	second := stopUntilArchived(t, env, key, id)
	if chainHas(env, second, first) || !a.HasSnapshot(first) {
		t.Fatal("no merged-away layer to test with")
	}
	quiet("stopped again")

	// Away when the hour ends: asked once it is back.
	a.Disconnect()
	hourAgo(env, id)
	env.S.UploadStranded()
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.Eventually("the disk is stored", func() bool { return isStored(env, second) })
	if !env.S.StoresAll(second) {
		t.Fatal("the head is stored without what it builds on")
	}
	req := a.UploadRequests()
	if slices.Contains(req, first) || !a.HasSnapshot(first) || req[len(req)-1] != second {
		t.Fatalf("asked for %v; merged away %s, head %s", req, first, second)
	}
	env.Eventually("shown as saved", func() bool {
		r := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil)
		return r.Str("sandbox.lastSnapshotStatus") == "completed" && r.Get("sandbox.snapshotAvailable") == true
	})
}

// Stopped and resumed on one node again and again, never away for an hour: the
// server still gets a copy a day.
func TestDiskResumedInTimeIsCopiedOnceADay(t *testing.T) {
	env, a, _ := twoNodes(t, servertest.NodeOptions{UploadOnRequest: true})
	id, first := lazyStop(t, env)
	env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	env.WaitState(env.AdminKey, id, "ready")
	env.S.UploadStranded()
	if r := a.UploadRequests(); len(r) != 0 {
		t.Fatalf("asked for %v on the first day", r)
	}
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET created_at=created_at-? WHERE id=?`, (25 * time.Hour).Milliseconds(), id)
	env.S.UploadStranded()
	env.Eventually("the disk is stored", func() bool { return isStored(env, first) })
	n := len(a.UploadRequests())
	second := stopUntilArchived(t, env, env.AdminKey, id)
	env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	env.WaitState(env.AdminKey, id, "ready")
	env.S.UploadStranded()
	if r := a.UploadRequests(); len(r) != n || isStored(env, second) {
		t.Fatalf("asked for %v right after a copy", r[n:])
	}
}

// A resume that waits for room does not send the disk up: it may well land on
// the node that has it.
func TestStoppedDiskRestsWhileItsResumeWaits(t *testing.T) {
	env := servertest.New(t)
	a := env.StartNode(servertest.NodeOptions{Name: "a", UploadOnRequest: true, Capacity: proto.Capacity{VCPU: 4, MemoryMiB: 8 << 10, DiskGiB: 4000, MaxSandboxes: 200}})
	id, first := lazyStop(t, env)
	full := createSandbox(t, env, env.AdminKey, nil)
	env.WaitState(env.AdminKey, full, "ready")
	env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	if sb, _ := env.S.SandboxByID(id); sb.NodeID != "" || sb.State != api.StateProvisioning {
		t.Fatalf("the resume does not wait: %s on %q", sb.State, sb.NodeID)
	}
	env.S.UploadStranded()
	if r := a.UploadRequests(); len(r) != 0 || isStored(env, first) {
		t.Fatalf("asked for %v", r)
	}
}

func TestLiveForkUploadsOnlyWhenItNeedsAnotherNode(t *testing.T) {
	env, a, b := twoNodes(t, servertest.NodeOptions{UploadOnRequest: true})
	key := env.AdminKey
	on := func(node string) map[string]any {
		return map[string]any{"placement": map[string]any{"node": node}}
	}
	src := createSandbox(t, env, key, on("a"))
	env.WaitState(key, src, "ready")
	base := storedLayer(t, env, a, src)
	fork := func(node string) string {
		t.Helper()
		r := env.Do(key, "POST", "/api/v1/sandboxes/"+src+"/fork", on(node))
		if r.Status != 202 {
			t.Fatalf("fork on %s: %s", node, r)
		}
		id := r.Str("id")
		env.WaitState(key, id, "ready")
		return headOf(env, id)
	}

	local := fork("a")
	env.S.UploadStranded()
	if local == "" || local == base || !a.HasSnapshot(local) || a.Uploading(local) ||
		isStored(env, local) || slices.Contains(a.UploadRequests(), local) {
		t.Fatalf("local fork layer %q did not stay on a, upload requests %v", local, a.UploadRequests())
	}

	remote := fork("b")
	if remote == "" || remote == local || !b.HasSnapshot(remote) || !env.S.StoresAll(remote) {
		t.Fatalf("remote fork did not get its new layer %q", remote)
	}
}

func TestNodeRemovalUploadsOnlyNeededLayers(t *testing.T) {
	env, a, b := twoNodes(t, servertest.NodeOptions{UploadOnRequest: true})
	key := env.AdminKey
	id, first := lazyStop(t, env)
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	env.WaitState(key, id, "ready")
	a.MergeNextSnapshot(id)
	a.HoldUploads()
	t.Cleanup(a.ReleaseUploads)
	obsolete, err := a.PeriodicSnapshot(id)
	if err != nil {
		t.Fatal(err)
	}
	a.LetNewUploadsThrough()

	// Keep the retired layer's only location recorded until removal checks it.
	allowDelete := make(chan struct{})
	defer close(allowDelete)
	a.During("DELETE /v1/snapshots/"+obsolete, func() { <-allowDelete })
	a.MergeNextSnapshot(id)
	head := stopUntilArchived(t, env, key, id)
	parent, _, _, _ := snapRow(t, env, head)
	base, _, _, _ := snapRow(t, env, parent)
	_, _, deleted, purged := snapRow(t, env, obsolete)
	if !deleted || purged || chainHas(env, head, obsolete) || chainHas(env, head, first) {
		t.Fatalf("expected retired layer %s and older stop %s outside the new chain %s", obsolete, first, head)
	}

	path := "/api/v1/nodes/" + a.ID
	if r := env.Do(key, "DELETE", path, nil); r.Status != 409 || r.Code() != "node_holds_snapshots" || r.Str("error.details.snapshots") != "4" {
		t.Fatalf("removing the node before the four needed layers upload: %s", r)
	}
	env.Eventually("old stop and new chain stored", func() bool {
		return env.S.StoresAll(first) && env.S.StoresAll(head)
	})
	want := []string{base, first, parent, head}
	got := a.UploadRequests()
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(slices.Compact(got), want) || isStored(env, obsolete) {
		t.Fatalf("upload requests %v, want %v", got, want)
	}
	if r := env.Do(key, "DELETE", path, nil); r.Status != 200 {
		t.Fatalf("removing the node after the uploads: %s", r)
	}
	if r := env.Do(key, "GET", "/api/v1/snapshots/"+first+"/download", nil); r.Status != 200 {
		t.Fatalf("download of the older stop: %s", r)
	}
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", map[string]any{"placement": map[string]any{"node": "b"}}); r.Status != 202 {
		t.Fatalf("resume after node removal: %s", r)
	}
	env.WaitState(key, id, "ready")
	if !b.HasSnapshot(head) {
		t.Fatal("resumed without the latest stop")
	}
}

// What needs a stopped disk on the server gets it at once.
func TestStoppedDiskGoesUpWhenNeeded(t *testing.T) {
	env, a, b := twoNodes(t, servertest.NodeOptions{UploadOnRequest: true})
	key := env.AdminKey
	onB := map[string]any{"placement": map[string]any{"node": "b"}}
	for _, c := range []struct {
		name string
		need func(id string)
	}{
		{"resume elsewhere", func(id string) { env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", onB) }},
		{"fork elsewhere", func(id string) { env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/fork", onB) }},
		{"save", func(id string) {
			env.Do(key, "POST", "/api/v1/saved-snapshots", map[string]any{"sandboxId": id, "name": "tpl"})
		}},
		{"download", func(id string) {
			if r := env.Do(key, "GET", "/api/v1/snapshots/"+head(env, id)+"/download", nil); r.Status != 409 || r.Get("error.details.retryable") != true {
				t.Fatalf("download of a disk on its node: %s", r)
			}
		}},
		{"node short of space", func(string) {
			_, _ = env.S.DB.Exec(`UPDATE nodes SET info=json_set(info,'$.capacity.diskShortGiB',5) WHERE id=?`, a.ID)
			env.S.UploadStranded()
			_, _ = env.S.DB.Exec(`UPDATE nodes SET info=json_remove(info,'$.capacity.diskShortGiB') WHERE id=?`, a.ID)
		}},
		{"node removed", func(string) {
			if r := env.Do(key, "DELETE", "/api/v1/nodes/"+a.ID, nil); r.Code() != "node_holds_snapshots" {
				t.Fatalf("removal of a node with the only copy: %s", r)
			}
		}},
		{"node drained", func(string) {
			env.Do(key, "PATCH", "/api/v1/nodes/"+a.ID, map[string]any{"disabled": true})
			env.S.UploadStranded()
			env.Do(key, "PATCH", "/api/v1/nodes/"+a.ID, map[string]any{"disabled": false})
		}},
		{"node evacuated", func(string) { env.Do(key, "POST", "/api/v1/nodes/"+a.ID+"/evacuate", map[string]any{"graceSec": 0}) }},
	} {
		id, head := lazyStop(t, env)
		if isStored(env, head) {
			t.Fatalf("%s: stored before anything needs it", c.name)
		}
		c.need(id)
		env.Eventually(c.name+": the disk is stored", func() bool { return isStored(env, head) })
		if strings.HasPrefix(c.name, "resume") {
			env.WaitState(key, id, "ready")
			if !b.HasSnapshot(head) {
				t.Fatal("not resumed from the stop")
			}
		}
	}
}

// The node with the only copy is away: a resume elsewhere says so. Whoever
// gives the newest disk up gets it back when the node returns first; so does
// a forced stop whose answer never came.
func TestStoppedDiskOnAwayNode(t *testing.T) {
	env, a, _ := twoNodes(t, servertest.NodeOptions{UploadOnRequest: true})
	key := env.AdminKey
	id := createSandbox(t, env, key, map[string]any{"placement": map[string]any{"node": "a"}})
	env.WaitState(key, id, "ready")
	old := storedLayer(t, env, a, id)
	head := stopUntilArchived(t, env, key, id)
	away := func() {
		a.Disconnect()
		env.Eventually("a offline", func() bool { return env.S.NodeConn(a.ID) == nil })
	}
	away()
	r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", map[string]any{"placement": map[string]any{"node": "b"}})
	if r.Code() != "snapshot_unavailable" || !strings.Contains(r.Str("message"), "only on the node a, which is offline") {
		t.Fatalf("resume elsewhere: %s", r)
	}
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", map[string]any{"force": true})
	if h := headOf(env, id); h != old {
		t.Fatalf("head %s after the forced stop, want %s", h, old)
	}
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.Eventually("the newest disk is the head again", func() bool { return headOf(env, id) == head })

	away()
	unheard := api.NewID(api.PrefixSnapshot, 20)
	a.AddLocalSnapshot(proto.SnapshotRef{ID: unheard, ParentID: head, SandboxID: id, CreatedAt: time.Now()})
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	env.Eventually("the layer nobody told the server of is the head", func() bool { return headOf(env, id) == unheard && isStored(env, unheard) })
}
