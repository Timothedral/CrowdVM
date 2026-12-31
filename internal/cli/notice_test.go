package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/client/clienttest"
	"github.com/crowdvm/crowdvm/internal/compat"
)

// slowCommand serves process 7, which runs until the test ends; its sandbox
// has to move from the second look on.
func slowCommand(e *env, id string) {
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}/stream", func(w http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(w)
		enc.Encode(map[string]any{"type": "attached", "processId": 7})
		for r.Context().Err() == nil {
			enc.Encode(map[string]any{"type": "heartbeat"})
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	})
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}", func(w http.ResponseWriter, r *http.Request) {
		clienttest.OK(w, "command.status", map[string]any{"processId": 7, "status": "running", "running": true, "stdout": "so far\n"})
	})
	e.f.On("GET /api/v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		if e.f.Count("GET /api/v1/sandboxes/"+id) > 3 {
			w.Header().Set(compat.NoticeHeader, compat.Notice{Kind: compat.NoticeMoving, ID: id, At: time.Now().Add(9 * time.Minute)}.String())
		}
		clienttest.OK(w, "sandbox.info", map[string]any{"sandbox": map[string]any{"id": id, "state": "ready"}})
	})
}

// A wait ends when its sandbox has to move, so that the agent behind it can act.
func TestWaitEndsWhenSandboxMoves(t *testing.T) {
	defer func(d time.Duration) { lookEvery = d }(lookEvery)
	lookEvery = 50 * time.Millisecond
	for _, args := range [][]string{{"7"}, {"7", "--json"}} {
		e := newEnv(t)
		id := e.f.AddSandbox("ready")
		slowCommand(e, id)
		start := time.Now()
		r := e.run(append([]string{"wait", id}, args...)...)
		if r.code != 124 || !strings.Contains(r.out, "so far") || time.Since(start) > 10*time.Second {
			t.Fatalf("%d %q %q", r.code, r.out, r.err)
		}
		if strings.Count(r.err, "WARNING") != 1 || !strings.Contains(r.err, "crowdvm resume "+id) {
			t.Fatalf("stderr %q", r.err)
		}
		if e.f.Count("DELETE ") != 0 {
			t.Fatal("wait stopped the command")
		}
	}
}

// A wait that starts when the move is known already waits on: it said so.
func TestWaitGoesOnAfterNotice(t *testing.T) {
	defer func(d time.Duration) { lookEvery = d }(lookEvery)
	lookEvery = 50 * time.Millisecond
	e := newEnv(t)
	id := e.f.AddSandbox("ready")
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(compat.NoticeHeader, compat.Notice{Kind: compat.NoticeMoving, ID: id, At: time.Now().Add(9 * time.Minute)}.String())
		enc := json.NewEncoder(w)
		enc.Encode(map[string]any{"type": "attached", "processId": 7})
		for range 15 {
			enc.Encode(map[string]any{"type": "heartbeat"})
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
		enc.Encode(map[string]any{"type": "exit", "processId": 7, "exitCode": 3})
	})
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}", func(w http.ResponseWriter, r *http.Request) {
		clienttest.OK(w, "command.status", map[string]any{"processId": 7, "status": "exited", "exitCode": 3})
	})
	r := e.run("wait", id, "7")
	if r.code != 3 || strings.Count(r.err, "WARNING") != 1 {
		t.Fatalf("%d %q %q", r.code, r.out, r.err)
	}
}

func TestNoticeText(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		n    compat.Notice
		want []string
	}{
		{compat.Notice{Kind: "moving", ID: "bx_1", At: now.Add(10 * time.Minute)}, []string{"in 10m 0s", "Sandbox bx_1", "Files stay", "All processes end", "Finish or save", "crowdvm stop bx_1 && crowdvm resume bx_1"}},
		{compat.Notice{Kind: "moving", ID: "bx_1", At: now, Lost: true}, []string{"bx_1 will be ERASED now", "Copy out"}},
		{compat.Notice{Kind: "moving", ID: "bx_1", At: now, Pinned: true}, []string{"stays stopped", "new sandbox"}},
		{compat.Notice{Kind: "moving", ID: "bx_1", At: now.Add(10 * time.Minute), GPU: true}, []string{"stops at", "another shared GPU", "Files stay", "All processes end"}},
		{compat.Notice{Kind: "moved", ID: "bx_1", At: now, GPU: true}, []string{"another shared GPU at", "All processes ended", "Restart"}},
		{compat.Notice{Kind: "wanted", ID: "bx_1", At: now}, []string{"waited since", "whole GPU", "crowdvm rm bx_1"}},
		{compat.Notice{Kind: "moved", ID: "bx_1", At: now}, []string{"bx_1 moved", "All processes ended", "Restart", now.Local().Format("15:04")}},
	} {
		s := noticeText(c.n, now)
		for _, w := range c.want {
			if !strings.Contains(s, w) {
				t.Errorf("%+v: %q lacks %q", c.n, s, w)
			}
		}
		if got, ok := compat.ParseNotice(c.n.String()); !ok || got.Kind != c.n.Kind || got.ID != c.n.ID || got.Lost != c.n.Lost || got.Pinned != c.n.Pinned || got.GPU != c.n.GPU || !got.At.Equal(c.n.At.Truncate(time.Second)) {
			t.Errorf("round trip: %+v", got)
		}
	}
	for _, s := range []string{"", "party; id=bx_1; at=2026-12-31T00:00:00Z", "moving; id=bx_1"} {
		if _, ok := compat.ParseNotice(s); ok {
			t.Errorf("%q parsed", s)
		}
	}
}
