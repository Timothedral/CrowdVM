package guest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// A client that lost the answer asks again with the same key: one process.
func TestStartKeyStartsOnce(t *testing.T) {
	e := newEnv(t, proto.GuestConfig{})
	body := map[string]any{"command": "echo x >> ran; sleep 0.3; exit 4", "detached": true, "startKey": "k1"}
	var mu sync.Mutex
	pids := map[any]int{}
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			code, m := e.do("POST", "/v1/commands", body)
			mu.Lock()
			defer mu.Unlock()
			if code != 200 {
				t.Errorf("start: %d %v", code, m)
			}
			pids[m["processId"]]++
		})
	}
	wg.Wait()
	if len(pids) != 1 {
		t.Fatalf("processes: %v", pids)
	}
	pollUntil(t, func() bool {
		_, m := e.do("GET", "/v1/commands/start-k1", nil)
		return m["exitCode"] == float64(4)
	})
	if b, _ := os.ReadFile(filepath.Join(e.home, "ran")); string(b) != "x\n" {
		t.Fatalf("ran %q", b)
	}
	// Also after it ended; and another key is another command.
	if _, m := e.do("POST", "/v1/commands", body); pids[m["processId"]] == 0 {
		t.Fatalf("started again: %v", m)
	}
	body["startKey"] = "k2"
	if _, m := e.do("POST", "/v1/commands", body); pids[m["processId"]] != 0 {
		t.Fatalf("k2 got the command of k1: %v", m)
	}
	if code, m := e.do("GET", "/v1/commands/start-nope", nil); code != 404 || m["code"] != "start_not_found" {
		t.Fatalf("unknown key: %d %v", code, m)
	}
}

// The key is in the history on disk, so it outlives the agent.
func TestStartKeySurvivesAgentRestart(t *testing.T) {
	e := newEnv(t, proto.GuestConfig{})
	body := map[string]any{"command": "echo x >> ran", "detached": true, "startKey": "k1"}
	_, first := e.do("POST", "/v1/commands", body)
	pollUntil(t, func() bool {
		_, m := e.do("GET", "/v1/commands/start-k1", nil)
		return m["exitCode"] == float64(0)
	})
	e2 := newEnvAt(t, proto.GuestConfig{}, e.home, e.data)
	if _, m := e2.do("POST", "/v1/commands", body); m["commandId"] != first["commandId"] {
		t.Fatalf("after a restart: %v, before %v", m, first)
	}
	if b, _ := os.ReadFile(filepath.Join(e.home, "ran")); string(b) != "x\n" {
		t.Fatalf("ran %q", b)
	}
}

// The frames of the attach stream say which command it is and how it ended.
func TestAttachTellsHowItEnded(t *testing.T) {
	e := newEnv(t, proto.GuestConfig{})
	_, st := e.do("POST", "/v1/commands", map[string]any{"detached": true, "command": "echo hi; sleep 5", "killAfterSeconds": 1})
	resp := e.raw("GET", fmt.Sprintf("/v1/commands/%.0f/stream", st["processId"]), nil)
	defer resp.Body.Close()
	var frames []map[string]any
	for dec := json.NewDecoder(resp.Body); ; {
		var f map[string]any
		if dec.Decode(&f) != nil {
			break
		}
		frames = append(frames, f)
	}
	first, last := frames[0], frames[len(frames)-1]
	if first["type"] != "attached" || first["commandId"] != st["commandId"] {
		t.Fatalf("first frame: %v", first)
	}
	if last["type"] != "exit" || last["commandId"] != st["commandId"] || last["timedOut"] != true || last["startedAt"] == nil || last["finishedAt"] == nil {
		t.Fatalf("last frame: %v", last)
	}
}

func pollUntil(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}
