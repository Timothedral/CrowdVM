package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/client/clienttest"
)

func TestLastLines(t *testing.T) {
	for _, c := range []struct {
		s    string
		n    int
		want string
	}{{"", 2, ""}, {"a\nb\nc\n", 2, "b\nc\n"}, {"a\nb\nc", 2, "b\nc"}, {"a\n", 5, "a\n"}, {"a\nb\n", 0, ""}, {"\n\n", 1, "\n"}} {
		if got := lastLines(c.s, c.n); got != c.want {
			t.Errorf("lastLines(%q, %d) = %q, want %q", c.s, c.n, got, c.want)
		}
	}
}

func TestWaitForProcess(t *testing.T) {
	e := newEnv(t)
	id := e.f.AddSandbox("ready")
	e.f.Exec = func(_, cmd string) (string, string, int) {
		if cmd == "make" {
			return "1\n2\n3\n", "bad\n", 9
		}
		return "", "", 0
	}
	r := e.run("exec", id, "--detach", "--json=false", "make")
	if r.code != 0 || !strings.Contains(r.err, "crowdvm wait "+id+" 4242") {
		t.Fatalf("detach: %d %q %q", r.code, r.out, r.err)
	}
	r = e.run("wait", id, "4242", "--lines", "2")
	if r.code != 9 || r.out != "2\n3\n" || !strings.HasPrefix(r.err, "bad\n") || !strings.Contains(r.err, "exit code 9") {
		t.Fatalf("wait: %d %q %q", r.code, r.out, r.err)
	}
	if r := e.run("wait", id, "4242", "--json"); r.code != 9 || r.last(t)["exitCode"] != float64(9) {
		t.Fatalf("wait --json: %d %q", r.code, r.out)
	}
	if e.f.Count("DELETE ") != 0 {
		t.Fatal("wait stopped the command")
	}
	if r := e.run("wait", id, "server"); r.code != 2 {
		t.Fatalf("not a pid: %d", r.code)
	}
	if r := e.run("wait", id); r.code != 2 || !strings.Contains(r.err, "--until") {
		t.Fatalf("nothing to wait for: %d %q %q", r.code, r.out, r.err)
	}
}

// A wait that gives up leaves the command alone and says so.
func TestWaitTimeoutLeavesCommand(t *testing.T) {
	e := newEnv(t)
	id := e.f.AddSandbox("ready")
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}/stream", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"type": "attached", "processId": 7})
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}", func(w http.ResponseWriter, r *http.Request) {
		clienttest.OK(w, "command.status", map[string]any{"processId": 7, "status": "running", "running": true, "stdout": "so far\n"})
	})
	start := time.Now()
	r := e.run("wait", id, "7", "--timeout", "1")
	if r.code != 124 || r.out != "so far\n" || !strings.Contains(r.err, "still runs") || time.Since(start) > 10*time.Second {
		t.Fatalf("%d %q %q", r.code, r.out, r.err)
	}
	if e.f.Count("DELETE ") != 0 {
		t.Fatal("wait stopped the command")
	}
}

// On a cut link the wait ends on time too: agents set --timeout just below the
// limit of their own tools.
func TestWaitEndsOnTime(t *testing.T) {
	for _, args := range [][]string{{"7"}, {"--until", "false"}} {
		for _, hang := range []bool{false, true} { // refused at once, or no answer
			for _, from := range []string{"POST ", "GET "} { // cut from the start, or only the stream and later
				t.Run(fmt.Sprint(args[0], hang, from), func(t *testing.T) {
					t.Parallel()
					e := newEnv(t)
					e.vars["CROWDVM_PATIENCE"] = "60"
					id := e.f.AddSandbox("ready")
					cut := func(w http.ResponseWriter, r *http.Request) {
						if hang {
							<-r.Context().Done()
						}
						panic(http.ErrAbortHandler)
					}
					for _, p := range []string{"POST ", "GET ", "DELETE "} {
						if p == "POST " && from != p {
							continue
						}
						e.f.On(p+"/api/v1/sandboxes/{id}/commands", cut)
						e.f.On(p+"/api/v1/sandboxes/{id}/commands/{pid}", cut)
						e.f.On(p+"/api/v1/sandboxes/{id}/commands/{pid}/stream", cut)
					}
					start := time.Now()
					r := e.run(append([]string{"wait", id, "--timeout", "1", "--json=false"}, args...)...)
					if d := time.Since(start); r.code != 124 || d > time.Second+lastLook+2*time.Second {
						t.Fatalf("exit %d after %s: %s", r.code, d, r.err)
					}
				})
			}
		}
	}
}

// Until the command runs nothing is lost: exec gives up after its --timeout,
// a minute at most, not after the ten minutes for a cut link.
func TestExecOfflineNode(t *testing.T) {
	for _, args := range [][]string{{}, {"--detach"}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.vars["CROWDVM_PATIENCE"] = "60"
			id := e.f.AddSandbox("ready")
			off := func(w http.ResponseWriter, r *http.Request) {
				clienttest.ErrorDetails(w, 502, "sandbox_direct_failed", "The node hosting this sandbox is offline; the call did not run.", map[string]any{"message": "sandbox_restoring"})
			}
			e.f.On("POST /api/v1/sandboxes/{id}/commands", off)
			start := time.Now()
			r := e.run(append(append([]string{"exec", id, "--timeout", "2", "--json=false"}, args...), "--", "true")...)
			if d := time.Since(start); r.code != 125 || d > 10*time.Second || !strings.Contains(r.err, "offline") {
				t.Fatalf("exit %d after %s: %s", r.code, d, r.err)
			}
		})
	}
}

func TestWaitUntil(t *testing.T) {
	e := newEnv(t)
	id := e.f.AddSandbox("ready")
	e.f.Exec = func(_, _ string) (string, string, int) { return "", "", 0 }
	if r := e.run("wait", id, "--until", "test -e it's"); r.code != 0 {
		t.Fatalf("%d %q", r.code, r.err)
	}
	if cmd := reqBody(t, e.f.Last("POST /api/v1/sandboxes/"+id+"/commands"))["command"].(string); !strings.Contains(cmd, `until bash -c 'test -e it'\''s'`) {
		t.Fatalf("command %q", cmd)
	}
	if r := e.run("wait", id, "7", "--until", "true"); r.code != 2 {
		t.Fatalf("both: %d", r.code)
	}
}

// The loop of wait --until has an end of its own, or it would run on in the
// sandbox when the CLI is killed. The wait goes on with a new one.
func TestWaitUntilInRounds(t *testing.T) {
	defer func(n int) { untilRound = n }(untilRound)
	untilRound = 1
	e := newEnv(t)
	id := e.f.AddSandbox("ready")
	var n atomic.Int32
	e.f.On("GET /api/v1/sandboxes/{id}/commands/{pid}/stream", func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1: // the first round, until its time is up
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case 2: // stopped
			json.NewEncoder(w).Encode(map[string]any{"type": "exit", "signal": "SIGTERM"})
		default:
			json.NewEncoder(w).Encode(map[string]any{"type": "exit", "exitCode": 0})
		}
	})
	if r := e.run("wait", id, "--until", "true"); r.code != 0 || e.f.Count("POST ") != 2 {
		t.Fatalf("exit %d after %d rounds: %s", r.code, e.f.Count("POST "), r.err)
	}
	if b := reqBody(t, e.f.Last("POST /api/v1/sandboxes/"+id+"/commands")); b["killAfterSeconds"] != float64(1+killBackstop) {
		t.Fatalf("no end: %v", b)
	}
}

// A check with a syntax error would be waited for forever.
func TestWaitUntilSyntaxError(t *testing.T) {
	e := newEnv(t)
	id := e.f.AddSandbox("ready")
	e.f.Exec = func(_, cmd string) (string, string, int) {
		out, err := exec.Command("timeout", "2", "bash", "-c", cmd).CombinedOutput()
		if err == nil {
			return "", "", 0
		}
		return "", string(out), err.(*exec.ExitError).ExitCode()
	}
	if r := e.run("wait", id, "--until", "if [ a", "--json=false"); r.code != 2 || !strings.Contains(r.err, "syntax error") {
		t.Fatalf("exit %d %q", r.code, r.err)
	}
}

// Commands agents typed that did not exist. `get` even suggested `new`.
func TestWhatAgentsType(t *testing.T) {
	e := newEnv(t)
	id := e.f.AddSandbox("ready")
	for _, args := range [][]string{{"get", id}, {"inspect", id}, {"whoami"}, {"nodes", "list"}, {"delete", id, "--yes", "--no-wait"}} {
		if r := e.run(args...); r.code != 0 {
			t.Errorf("%v: exit %d %s", args, r.code, r.err)
		}
	}
	if r := e.run("status", id); r.code != 2 || !strings.Contains(r.err, "crowdvm info "+id) {
		t.Errorf("status ID: %d %q", r.code, r.err)
	}
}

// An unreachable server says nothing about the login: agents asked their
// human to sign in again.
func TestStatusCheckServerAway(t *testing.T) {
	defer func(d time.Duration) { checkPatience = d }(checkPatience)
	checkPatience = 300 * time.Millisecond
	e := newEnv(t)
	e.f.Close()
	if r := e.run("status", "--check"); r.code != 125 || !strings.Contains(r.err, "do not sign in again") {
		t.Fatalf("%d %q", r.code, r.err)
	}
}
