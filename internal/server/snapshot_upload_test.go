package server_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

func TestFailedNamedSnapshot(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(map[bool]string{false: "after-recording", true: "before-recording"}[early], func(t *testing.T) {
			env := servertest.New(t)
			opts := servertest.NodeOptions{NoUpload: true}
			if early {
				opts.SnapshotUploadError = "sha256 mismatch"
			}
			n := env.StartNode(opts)
			key := env.AdminKey
			id := createSandbox(t, env, key, nil)
			env.WaitState(key, id, "ready")
			if r := env.Do(key, "POST", "/api/v1/saved-snapshots", map[string]any{"sandboxId": id, "name": "broken"}); r.Status != 202 {
				t.Fatalf("save: %s", r)
			}
			if !early {
				env.Eventually("save's snapshot recorded", func() bool {
					_, err := env.S.SnapshotByID(pendingOf(env, "broken"))
					return err == nil
				})
				d, _ := json.Marshal(map[string]string{"snapshotId": pendingOf(env, "broken"), "error": "sha256 mismatch"})
				r8NodeEvent(t, env, n, proto.Event{SandboxID: id, Type: proto.EvSnapshotFailed, Data: d})
			}
			r := env.WaitFor(key, "/api/v1/saved-snapshots/broken", "snapshot.status", 5*time.Second, "failed")
			if r.Str("snapshot.available") != "false" || !strings.Contains(r.Str("snapshot.error"), "sha256 mismatch") {
				t.Fatalf("failed save: %s", r)
			}
			if r := env.Do(key, "GET", "/api/v1/saved-snapshots", nil); len(r.Get("snapshots").([]any)) != 0 || r.Str("allowance.used") != "0" {
				t.Fatalf("failed save listed or charged: %s", r)
			}
			if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"from": "broken"}); r.Status != 409 || r.Code() != "snapshot_failed" || !strings.Contains(r.Str("error.message"), "sha256 mismatch") {
				t.Fatalf("create from failed save: %s", r)
			}
		})
	}
}

func TestNamedSnapshotKeepsUploadingPastTimeout(t *testing.T) {
	t.Cleanup(server.SetSavingTimeout(400 * time.Millisecond))
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{NoUpload: true})
	layer := startPendingSave(t, env)
	streamSnapshot(t, env, n, layer, 40*time.Millisecond, 16)
	env.WaitFor(env.AdminKey, "/api/v1/saved-snapshots/slow", "snapshot.status", 5*time.Second, "ready")
}

func TestNamedSnapshotTimesOutWithoutUploadProgress(t *testing.T) {
	for _, disconnected := range []bool{false, true} {
		t.Run(map[bool]string{false: "stalled", true: "node-offline"}[disconnected], func(t *testing.T) {
			t.Cleanup(server.SetSavingTimeout(400 * time.Millisecond))
			env := servertest.New(t)
			n := env.StartNode(servertest.NodeOptions{})
			n.HoldUploads()
			t.Cleanup(n.ReleaseUploads)
			layer := startPendingSave(t, env)
			if disconnected {
				n.Disconnect()
			} else if !n.Uploading(layer) {
				t.Fatal("snapshot upload is not in flight")
			}
			r := env.WaitFor(env.AdminKey, "/api/v1/saved-snapshots/slow", "snapshot.status", 5*time.Second, "failed")
			if !strings.HasPrefix(r.Str("snapshot.error"), "save_timeout:") {
				t.Fatalf("save failed for another reason: %s", r)
			}
		})
	}
}

func TestPendingSaveGetsNewUploadWindowAfterRestart(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{NoUpload: true})
	layer := startPendingSave(t, env)
	// The upload window elapsed while the server was down.
	if _, err := env.S.DB.Exec(`UPDATE saved_snapshots SET saving_since=1, updated_at=1 WHERE name='slow'`); err != nil {
		t.Fatal(err)
	}
	restartServer(t, env, nil)
	env.S.Reap()
	if r := env.Do(env.AdminKey, "GET", "/api/v1/saved-snapshots/slow", nil); r.Str("snapshot.status") != "saving" {
		t.Fatalf("save after restart: %s", r)
	}
	if err := n.Connect(); err != nil {
		t.Fatal(err)
	}
	streamSnapshot(t, env, n, layer, time.Millisecond, 1)
	env.WaitFor(env.AdminKey, "/api/v1/saved-snapshots/slow", "snapshot.status", 5*time.Second, "ready")
}

func startPendingSave(t *testing.T, env *servertest.Env) string {
	t.Helper()
	id := createSandbox(t, env, env.AdminKey, nil)
	env.WaitState(env.AdminKey, id, "ready")
	if r := env.Do(env.AdminKey, "POST", "/api/v1/saved-snapshots", map[string]any{"sandboxId": id, "name": "slow"}); r.Status != 202 {
		t.Fatalf("save: %s", r)
	}
	var layer string
	env.Eventually("save's snapshot recorded", func() bool {
		layer = pendingOf(env, "slow")
		_, err := env.S.SnapshotByID(layer)
		return err == nil
	})
	return layer
}

// Send one PUT in pieces so no layer completes during the idle window.
func streamSnapshot(t *testing.T, env *servertest.Env, n *servertest.FakeNode, layer string, interval time.Duration, chunks int) {
	t.Helper()
	body, writer := io.Pipe()
	defer writer.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequest("PUT", env.URL+"/node/v1/blobs/snapshot/"+layer, body)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(chunks)
	req.Header.Set("Authorization", "Bearer "+n.Token)
	done := make(chan error, 1)
	go func() {
		resp, err := client.Do(req)
		if err == nil {
			data, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				err = fmt.Errorf("upload: %d %s", resp.StatusCode, data)
			}
		}
		done <- err
	}()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for range chunks {
		<-tick.C
		if _, err := io.WriteString(writer, "x"); err != nil {
			t.Fatalf("streaming snapshot: %v (request: %v)", err, <-done)
		}
	}
	writer.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSavedSnapshotRequiresUploadedChain(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	parent := storedLayer(t, env, n, id)
	if r := env.Do(key, "POST", "/api/v1/saved-snapshots", map[string]any{"sandboxId": id, "name": "template"}); r.Status != 202 {
		t.Fatalf("save: %s", r)
	}
	r := env.WaitFor(key, "/api/v1/saved-snapshots/template", "snapshot.status", 5*time.Second, "ready")
	snap := r.Str("snapshot.snapshotId")
	for _, layer := range []string{snap, parent} {
		// The trigger keeps the node's late second report from storing it again.
		if _, err := env.S.DB.Exec(`CREATE TRIGGER missing AFTER UPDATE OF uploaded_at ON snapshots WHEN NEW.uploaded_at IS NOT NULL AND NEW.id='` + layer + `'
			BEGIN UPDATE snapshots SET uploaded_at=NULL WHERE id=NEW.id; END; UPDATE snapshots SET uploaded_at=NULL WHERE id='` + layer + `'`); err != nil {
			t.Fatal(err)
		}
		if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"from": "template"}); r.Status != 409 || r.Code() != "snapshot_not_ready" || !strings.Contains(r.Str("error.message"), "has not finished uploading") {
			t.Fatalf("create with missing layer %s: %s", layer, r)
		}
		if _, err := env.S.DB.Exec(`DROP TRIGGER missing; UPDATE snapshots SET uploaded_at=created_at WHERE id='` + layer + `'`); err != nil {
			t.Fatal(err)
		}
	}

	// A failed replacement keeps the last successfully uploaded disk usable.
	b := env.StartNode(servertest.NodeOptions{SnapshotUploadError: "sha256 mismatch"})
	replacement := createSandbox(t, env, key, map[string]any{"placement": map[string]any{"node": b.ID}})
	env.WaitState(key, replacement, "ready")
	if r := env.Do(key, "POST", "/api/v1/saved-snapshots", map[string]any{"sandboxId": replacement, "name": "template"}); r.Status != 202 {
		t.Fatalf("re-save: %s", r)
	}
	env.WaitFor(key, "/api/v1/saved-snapshots/template", "snapshot.status", 5*time.Second, "failed")
	if r := env.Do(key, "GET", "/api/v1/saved-snapshots", nil); r.Str("snapshots.0.snapshotId") != snap || r.Str("snapshots.0.status") != "failed" {
		t.Fatalf("last good save lost: %s", r)
	}
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"from": "template"}); r.Status != 202 {
		t.Fatalf("create from last good save: %s", r)
	}
}

type countedUpload struct{ reads atomic.Int32 }

func (r *countedUpload) Read(p []byte) (int, error) {
	r.reads.Add(1)
	return len(p), nil
}

func TestSnapshotUploadChecksSpaceBeforeReadingBody(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{})
	client := &http.Client{Transport: &http.Transport{ExpectContinueTimeout: time.Second}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	for _, contentLength := range []bool{true, false} {
		body := &countedUpload{}
		req, err := http.NewRequest("PUT", env.URL+"/node/v1/blobs/snapshot/snap_full", io.NopCloser(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+n.Token)
		req.Header.Set("Expect", "100-continue")
		if contentLength {
			req.ContentLength = 1 << 62
		} else {
			ref, _ := json.Marshal(proto.SnapshotRef{ID: "snap_full", SizeBytes: 1 << 62})
			req.Header.Set("X-Crowdvm-Snapshot", string(ref))
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusInsufficientStorage || !strings.Contains(string(b), "server blob store is full:") || !strings.Contains(string(b), "GiB free, upload needs") || !strings.Contains(string(b), "1 GiB reserve") {
			t.Fatalf("space refusal: %d %s", resp.StatusCode, b)
		}
		if body.reads.Load() != 0 {
			t.Fatal("upload body read before checking space")
		}
		if _, err := env.S.Blobs.Stat(store.BlobSnapshot, "snap_full"); err == nil {
			t.Fatal("refused upload stored a blob")
		}
	}
}
