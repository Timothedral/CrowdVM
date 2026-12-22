package cli

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/client/clienttest"
)

// waitGets answers the waiter's GETs with f(n), n counting from 1, and
// returns how many came.
func waitGets(e *env, id string, f func(n int32, r *http.Request) string) *atomic.Int32 {
	var n atomic.Int32
	e.f.On("GET /api/v1/sandboxes/"+id, func(w http.ResponseWriter, r *http.Request) {
		if st := f(n.Add(1), r); st != "" {
			clienttest.OK(w, "sandbox.info", map[string]any{"sandbox": map[string]any{"id": id, "state": st}})
		}
	})
	return &n
}

// A held answer that never arrives (laptop sleep, wifi gap): the waiter asks
// again instead of waiting for the connection to die.
func TestWaitReadyAsksAgainAfterLostAnswer(t *testing.T) {
	oldHeld, oldReady := heldAnswer, readyTimeout
	heldAnswer, readyTimeout = 100*time.Millisecond, 3*time.Second
	defer func() { heldAnswer, readyTimeout = oldHeld, oldReady }()
	e := newEnv(t)
	id := e.f.AddSandbox("archived")
	n := waitGets(e, id, func(n int32, r *http.Request) string {
		if n == 1 {
			<-r.Context().Done()
			return ""
		}
		return "ready"
	})
	if r := e.run("resume", id, "--json=false"); r.code != 0 || !strings.Contains(r.out, "ready") || n.Load() != 2 {
		t.Fatalf("%d requests, exit %d %q %q", n.Load(), r.code, r.out, r.err)
	}
}

// An older server does not hold the answer: the waiter still pauses between
// two requests.
func TestWaitReadyPacesItselfWithOldServer(t *testing.T) {
	e := newEnv(t)
	id := e.f.AddSandbox("archived")
	start := time.Now()
	n := waitGets(e, id, func(n int32, _ *http.Request) string {
		if n > 50 {
			return "ready"
		}
		return "provisioning"
	})
	r := e.run("resume", id, "--json=false")
	if d := time.Since(start); r.code != 0 || d < 50*2*time.Millisecond { // Poll is 2 ms in tests
		t.Fatalf("%d requests in %v, exit %d %q", n.Load(), d, r.code, r.err)
	}
}
