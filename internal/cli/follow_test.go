package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/client/clienttest"
)

// A quiet command whose stream is cut again and again is neither given up on
// nor stopped.
func TestExecQuietCommandOutlivesCuts(t *testing.T) {
	e := newEnv(t)
	e.f.OldGuest = true
	id := e.f.AddSandbox("ready")
	var n atomic.Int32
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}/stream", func(w http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(w)
		if n.Add(1) <= 40 {
			enc.Encode(map[string]any{"type": "attached"})
			enc.Encode(map[string]any{"type": "heartbeat"})
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		enc.Encode(map[string]any{"type": "exit", "exitCode": 0})
	})
	if r := e.run("exec", id, "--timeout", "0", "--json=false", "make"); r.code != 0 || e.f.Count("DELETE ") != 0 {
		t.Fatalf("exit %d after %d streams, stopped %d times: %s", r.code, n.Load(), e.f.Count("DELETE "), r.err)
	}
}

// A stream that goes silent is dead: the sandbox sends a heartbeat every 15 s.
func TestExecSilentStream(t *testing.T) {
	defer func(d time.Duration) { silence = d }(silence)
	silence = 200 * time.Millisecond
	e := newEnv(t)
	id := e.f.AddSandbox("ready")
	var n atomic.Int32
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}/stream", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		if n.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"type": "exit", "exitCode": 5})
	})
	if r := e.run("exec", id, "--attach", "9"); r.code != 5 || n.Load() != 2 {
		t.Fatalf("exit %d, %d streams: %s", r.code, n.Load(), r.err)
	}
}

// When CrowdVM is gone for good, exit 125 says so and how to go on, and the
// command is left alone.
func TestExecInfraFailure(t *testing.T) {
	e := newEnv(t)
	e.vars["CROWDVM_PATIENCE"] = "1"
	var back atomic.Bool
	e.f.OldGuest = true
	id := e.f.AddSandbox("ready")
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}/stream", func(w http.ResponseWriter, r *http.Request) {
		if !back.Load() {
			panic(http.ErrAbortHandler)
		}
		json.NewEncoder(w).Encode(map[string]any{"type": "exit", "exitCode": 1})
	})
	r := e.run("exec", id, "--json=false", "false")
	if r.code != 125 || !strings.Contains(r.err, "crowdvm exec "+id+" --attach 4242") || e.f.Count("DELETE ") != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err)
	}
	// The command's own failure stays its own, and so does the sandbox's.
	back.Store(true)
	if r := e.run("exec", id, "--json=false", "false"); r.code != 1 || strings.Contains(r.err, "comes from CrowdVM") {
		t.Fatalf("exit %d: %s", r.code, r.err)
	}
	if r := e.run("exec", "bx_missing", "true"); r.code != 125 || !strings.Contains(r.out+r.err, "sandbox_not_found") {
		t.Fatalf("exit %d: %s", r.code, r.err)
	}
}

// Time ran out while the connection was away, but the command had ended by
// itself before: that is the result.
func TestExecTimeoutAfterTheEnd(t *testing.T) {
	e := newEnv(t)
	e.f.OldGuest = true
	id := e.f.AddSandbox("ready")
	var stopped atomic.Bool
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}/stream", func(w http.ResponseWriter, r *http.Request) {
		if !stopped.Load() {
			panic(http.ErrAbortHandler)
		}
		enc := json.NewEncoder(w)
		enc.Encode(map[string]any{"type": "stdout", "data": "done\n", "nextOffset": 5})
		enc.Encode(map[string]any{"type": "exit", "exitCode": 6})
	})
	e.f.On("DELETE /api/v1/sandboxes/{id}/commands/{pid}", func(w http.ResponseWriter, r *http.Request) {
		stopped.Store(true)
		clienttest.OK(w, "command.stopped", map[string]any{"processId": 4242, "running": false, "signaled": false})
	})
	if r := e.run("exec", id, "--timeout", "1", "--json=false", "make"); r.code != 6 || r.out != "done\n" {
		t.Fatalf("exit %d %q %q", r.code, r.out, r.err)
	}
}

// After a restart of the sandbox the process id of a command can belong to
// another one: exec neither passes that off as its own nor stops it.
func TestExecProcessIDUsedAgain(t *testing.T) {
	for _, old := range []bool{false, true} {
		for _, timeout := range []string{"0", "2"} {
			t.Run(fmt.Sprintf("old=%v timeout=%s", old, timeout), func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				e.f.OldGuest = old
				id := e.f.AddSandbox("ready")
				attached := func(cmd string) map[string]any {
					fr := map[string]any{"type": "attached", "processId": 4242}
					if !old {
						fr["commandId"] = cmd
					}
					return fr
				}
				start := func(w http.ResponseWriter) {
					enc := json.NewEncoder(w)
					enc.Encode(attached("cmd_1"))
					enc.Encode(map[string]any{"type": "stdout", "data": "mine\n", "nextOffset": 5})
					w.(http.Flusher).Flush()
					time.Sleep(1100 * time.Millisecond) // the restart
					panic(http.ErrAbortHandler)
				}
				var n atomic.Int32
				e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}/stream", func(w http.ResponseWriter, r *http.Request) {
					if n.Add(1) == 1 {
						start(w)
					}
					enc := json.NewEncoder(w)
					enc.Encode(attached("cmd_2"))
					enc.Encode(map[string]any{"type": "stdout", "data": "theirs\n", "nextOffset": 12})
					if timeout == "0" {
						enc.Encode(map[string]any{"type": "exit", "exitCode": 0})
						return
					}
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				})
				e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}", func(w http.ResponseWriter, r *http.Request) {
					clienttest.OK(w, "command.status", map[string]any{"processId": 4242, "commandId": "cmd_2", "status": "running", "running": true})
				})
				r := e.run("exec", id, "--timeout", timeout, "--json=false", "make")
				if r.code != 125 || r.out != "mine\n" || !strings.Contains(r.err, "history "+id+" cmd_1") || e.f.Count("DELETE ") != 0 {
					t.Fatalf("exit %d, stopped %d times: %q %q", r.code, e.f.Count("DELETE "), r.out, r.err)
				}
			})
		}
	}
}

// Time runs out while the sandbox cannot be reached, and it restarted
// meanwhile: the command with our process id is not ours to stop.
func TestExecTimeoutStopsOnlyItsOwn(t *testing.T) {
	e := newEnv(t)
	e.f.OldGuest = true
	id := e.f.AddSandbox("ready")
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}/stream", func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) })
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}", func(w http.ResponseWriter, r *http.Request) {
		clienttest.OK(w, "command.status", map[string]any{"processId": 4242, "commandId": "cmd_2", "status": "running", "running": true})
	})
	r := e.run("exec", id, "--timeout", "1", "--json=false", "make")
	if r.code != 125 || e.f.Count("DELETE ") != 0 || strings.Contains(r.err, "not stopped") {
		t.Fatalf("exit %d, stopped %d times: %s", r.code, e.f.Count("DELETE "), r.err)
	}
}

// A guest agent that restarted sees the end of a command it did not start, but
// not its exit code. That is not a failure of the command.
func TestExitCodeUnknown(t *testing.T) {
	e := newEnv(t)
	id := e.f.AddSandbox("ready")
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}/stream", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"type": "exit", "status": "exited", "exitCode": nil, "signal": nil})
	})
	for _, args := range [][]string{{"exec", id, "--attach", "9"}, {"wait", id, "9"}} {
		if r := e.run(append(args, "--json=false")...); r.code != 125 || !strings.Contains(r.err, "unknown") {
			t.Fatalf("%v: exit %d %q", args, r.code, r.err)
		}
	}
	if r := e.run("exec", id, "--json=false", "make"); r.code != 125 || e.f.Count("DELETE ") != 0 {
		t.Fatalf("exit %d %q", r.code, r.err)
	}
}
