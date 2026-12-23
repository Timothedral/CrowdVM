package server_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/server/servertest"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

// A base image goes a week after nothing needed it any more, and only then.
func TestOldImagesGo(t *testing.T) {
	env := servertest.New(t)
	node := env.StartNode(servertest.NodeOptions{})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.WaitState(key, id, "archived")
	env.Eventually("stored", stored(env, head(env, id)))
	snap := head(env, id)

	const day = 24 * time.Hour
	add := func(img string, age time.Duration) {
		t.Helper()
		data := strings.NewReader("data of " + img)
		room, err := env.S.Blobs.Reserve(store.BlobImage, data.Size(), false)
		if err != nil {
			t.Fatal(err)
		}
		defer room.Close()
		if _, err := env.S.Blobs.Put(store.BlobImage, img, data, "", room); err != nil {
			t.Fatal(err)
		}
		set(t, env, `INSERT INTO images(id,created_at) VALUES(?,?)`, img, time.Now().Add(-age).UnixMilli())
	}
	has := func(img string) bool { _, err := env.S.Blobs.Stat(store.BlobImage, img); return err == nil }
	sweep := func() []string { // eight days later, and what nodes are told then
		t.Helper()
		env.S.SweepImages()
		set(t, env, `UPDATE images SET last_needed_at=last_needed_at-?`, (8 * day).Milliseconds())
		env.S.SweepImages()
		st, body := r11NodeReq(t, env, node.Token, "GET", "/node/v1/images", nil)
		var out struct{ Unneeded []string }
		if json.Unmarshal(body, &out) != nil {
			t.Fatalf("%d %s", st, body)
		}
		return out.Unneeded
	}
	add("os-24.04-v9", 1*day) // the default
	add("os-24.04-v1", 90*day)
	add("os-24.04-v2", 80*day)
	add("os-24.04-minimal-v1", 70*day)
	add("os-24.04-minimal-v2", 60*day) // the newest of its name

	env.S.SweepImages()
	for _, img := range []string{"os-24.04-v1", "os-24.04-minimal-v1"} {
		if !has(img) {
			t.Fatalf("%s went at the first sweep, without its week", img)
		}
	}
	// Whoever needs v1: the stopped sandbox, then only a snapshot of a deleted one.
	set(t, env, `UPDATE snapshots SET image_id='os-24.04-v9' WHERE sandbox_id=?`, id)
	needs := func(what, img string) {
		t.Helper()
		gone := sweep()
		if !has(img) || slices.Contains(gone, img) {
			t.Fatalf("%s needs %s, and it is gone", what, img)
		}
	}
	for _, state := range []string{"archived", "error"} {
		set(t, env, `UPDATE sandboxes SET image_id='os-24.04-v1', node_id=NULL, state=? WHERE id=?`, state, id)
		needs("a sandbox in state "+state, "os-24.04-v1")
	}
	add("os-24.04-v3", 75*day)
	set(t, env, `UPDATE sandboxes SET image_id='' WHERE id=?`, id)
	needs("a sandbox that does not say its image possibly", "os-24.04-v3")
	set(t, env, `UPDATE sandboxes SET image_id='os-24.04-v9', deleted_at=1 WHERE id=?`, id)
	set(t, env, `UPDATE snapshots SET image_id='os-24.04-v3', uploaded_at=NULL, deleted_at=1, purged_at=NULL WHERE id=?`, snap)
	needs("a layer only a node holds", "os-24.04-v3")
	set(t, env, `UPDATE snapshots SET purged_at=1`)
	gone := sweep()
	want := []string{"os-24.04-minimal-v1", "os-24.04-v1", "os-24.04-v2", "os-24.04-v3"}
	if !slices.Equal(gone, want) {
		t.Fatalf("nodes may erase %v, want %v", gone, want)
	}
	for _, img := range want {
		if has(img) {
			t.Errorf("%s is still stored", img)
		}
	}
	for _, img := range []string{"os-24.04-v9", "os-24.04-minimal-v2"} {
		if !has(img) {
			t.Errorf("the newest image %s is gone", img)
		}
	}
}
