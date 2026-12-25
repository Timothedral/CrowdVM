package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/client/clienttest"
)

// taskServer gives places in a sandbox that is there already.
type taskServer struct {
	e     *env
	puts  []map[string]any
	place func(n int, req map[string]any, w http.ResponseWriter) bool // true: it answered
}

func newTaskServer(t *testing.T) *taskServer {
	ask := taskAsk
	taskAsk = 5 * time.Millisecond
	t.Cleanup(func() { taskAsk = ask })
	s := &taskServer{e: newEnv(t)}
	sb := map[string]any{"id": "bx_tasks001", "state": "ready"}
	s.e.f.Sandboxes["bx_tasks001"] = sb
	s.e.f.On("PUT /api/v1/tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		s.puts = append(s.puts, req)
		if s.place != nil && s.place(len(s.puts), req, w) {
			return
		}
		clienttest.OK(w, "task", map[string]any{"task": map[string]any{"id": r.PathValue("id"), "sandboxId": "bx_tasks001",
			"directory": "/home/user/tasks/" + r.PathValue("id"), "memoryGB": req["memoryGB"]}})
	})
	s.e.f.On("DELETE /api/v1/tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		clienttest.OK(w, "task.deleted", map[string]any{"id": r.PathValue("id")})
	})
	return s
}

// commands answers the n-th command with an output line and an exit frame.
func (s *taskServer) commands(exit func(n int) map[string]any) *[]map[string]any {
	var got []map[string]any
	s.e.f.On("POST /api/v1/sandboxes/{id}/commands", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		got = append(got, req)
		clienttest.OK(w, "command.started", map[string]any{"processId": len(got), "commandId": "cmd_1"})
	})
	s.e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}/stream", func(w http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(w)
		out := fmt.Sprintf("run %d\n", len(got))
		enc.Encode(map[string]any{"type": "attached", "processId": len(got), "commandId": "cmd_1"})
		enc.Encode(map[string]any{"type": "stdout", "data": out, "nextOffset": len(out)})
		f := map[string]any{"type": "exit", "exitCode": 0, "status": "exited", "commandId": "cmd_1", "finishedAt": "2026-01-01T00:00:00Z"}
		for k, v := range exit(len(got)) {
			f[k] = v
		}
		enc.Encode(f)
	})
	return &got
}

func TestTask(t *testing.T) {
	s := newTaskServer(t)
	cmds := s.commands(func(int) map[string]any { return map[string]any{"exitCode": 3} })
	s.place = func(n int, req map[string]any, w http.ResponseWriter) bool {
		if n < 3 {
			clienttest.Error(w, 503, "no_ready_machine", "No machine has room for the task right now.")
		}
		return n < 3
	}
	r := s.e.run("task", "--memory", "2", "--timeout", "9", "--", "make", "a b")
	if r.code != 3 || r.out != "run 1\n" || strings.Count(r.err, "waiting for room") != 1 {
		t.Fatalf("exit %d, out %q: %s", r.code, r.out, r.err)
	}
	c := (*cmds)[0]
	if line, _ := c["command"].(string); c["memoryMiB"] != 2048.0 || !strings.HasPrefix(line, "mkdir -p") || !strings.HasSuffix(line, "\nmake 'a b'") {
		t.Fatalf("command: %v", c)
	}
	if s.e.f.Find("DELETE", "/api/v1/tasks/"+c["startKey"].(string)) == nil {
		t.Fatal("place not given back")
	}
}

// It starts again when its place is lost, and prints one run only.
func TestTaskStartsAgain(t *testing.T) {
	s := newTaskServer(t)
	left := 2
	s.place = func(n int, req map[string]any, w http.ResponseWriter) bool {
		if req["sandboxId"] == nil || left == 0 {
			return false
		}
		left--
		clienttest.Error(w, 410, "task_lost", "The task lost its place.")
		return true
	}
	s.commands(func(n int) map[string]any { return map[string]any{"exitCode": map[bool]int{true: 143}[n != 3]} })
	if r := s.e.run("task", "--", "make"); r.code != 0 || r.out != "run 3\n" || strings.Count(r.err, "starting it again") != 2 {
		t.Fatalf("exit %d, out %q: %s", r.code, r.out, r.err)
	}
	left = 100
	if r := s.e.run("task", "--", "make"); r.code != 125 || !strings.Contains(r.err, "lost its place 4 times") {
		t.Fatalf("exit %d: %s", r.code, r.err)
	}
}

func TestTaskGetsMoreMemory(t *testing.T) {
	s := newTaskServer(t)
	s.commands(func(n int) map[string]any {
		return map[string]any{"exitCode": 137, "signal": "SIGKILL", "oomKilled": true}
	})
	r := s.e.run("task", "--", "make")
	var asked []any
	for _, p := range s.puts {
		if p["sandboxId"] == nil {
			asked = append(asked, p["memoryGB"])
		}
	}
	if !slices.Equal(asked, []any{1.0, 2.0, 4.0, 7.0}) || r.code != 137 || !strings.Contains(r.err, "for more use crowdvm run") {
		t.Fatalf("asked for %v GB, exit %d: %s", asked, r.code, r.err)
	}
}

func TestTaskOnAnOldServer(t *testing.T) {
	e := newEnv(t)
	if r := e.run("task", "--", "true"); r.code != 125 || !strings.Contains(r.err, "too old for tasks") {
		t.Fatalf("exit %d: %s", r.code, r.err)
	}
	if r := e.run("task", "--memory", "9", "--", "true"); r.code == 0 || e.f.Count("PUT /api/v1/tasks/") > 1 {
		t.Fatalf("exit %d: %s", r.code, r.err)
	}
}
