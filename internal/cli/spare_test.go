package cli

import (
	"net/http"
	"strings"
	"testing"

	"github.com/crowdvm/crowdvm/internal/client/clienttest"
)

// run --spare exits with 125 and says why when the server took the machine;
// what the command left behind does not matter.
func TestRunSpareEnded(t *testing.T) {
	e := newEnv(t)
	sb := map[string]any{"id": "bx_spare001", "state": "ready", "placement": map[string]any{"spare": true}}
	e.f.On("POST /api/v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		clienttest.OK(w, "sandbox.created", map[string]any{"sandbox": sb})
	})
	e.f.On("GET /api/v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		clienttest.OK(w, "sandbox", map[string]any{"sandbox": sb})
	})
	e.f.On("POST /api/v1/sandboxes/{id}/commands", func(w http.ResponseWriter, r *http.Request) {
		sb["state"], sb["spareEnded"] = "archived", true
		clienttest.Error(w, 409, "sandbox_stopped", "The sandbox is stopped.")
	})
	r := e.run("run", "--json=false", "--spare", "--", "make")
	if b := reqBody(t, e.f.Find("POST", "/api/v1/sandboxes")); b["spare"] != true {
		t.Fatalf("request: %v", b)
	}
	if r.code != 125 || !strings.Contains(r.err, "the machine was needed for another sandbox") || !strings.Contains(r.err, "start the job again") {
		t.Fatalf("exit %d: %s", r.code, r.err)
	}
}

// A server that does not know spare sandboxes makes an ordinary one.
func TestSpareOnAnOldServer(t *testing.T) {
	for _, args := range [][]string{{"run", "--json=false", "--spare", "--", "true"}, {"new", "--json=false", "--spare"}} {
		e := newEnv(t)
		r := e.run(args...)
		if r.code == 0 || !strings.Contains(r.err, "too old for --spare") || e.f.Count("DELETE /api/v1/sandboxes/") != 1 {
			t.Fatalf("%v: exit %d, %d deletes: %s", args, r.code, e.f.Count("DELETE /api/v1/sandboxes/"), r.err)
		}
	}
}
