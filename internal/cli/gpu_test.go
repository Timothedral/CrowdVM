package cli

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/client/clienttest"
)

func TestGPUFlags(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		flag, key string
		val       any
		note      string
	}{
		{"--gpu", "sharedGpu", "vulkan", "no CUDA"},
		{"--gpu=opengl", "sharedGpu", "opengl", "OpenGL only"},
		{"--shared-gpu", "sharedGpu", "vulkan", "no CUDA"}, // its name before 0.1.18
		{"--whole-gpu", "gpu", true, "Delete it right after"},
	} {
		r := e.mustRun("new", c.flag)
		pl, _ := reqBody(t, e.f.Find("POST", "/api/v1/sandboxes"))["placement"].(map[string]any)
		if len(pl) != 1 || pl[c.key] != c.val || strings.Count(r.err, c.note) != 1 {
			t.Errorf("%s: %v %q", c.flag, pl, r.err)
		}
	}
}

// In line for a whole GPU the wait goes on past readyTimeout, and says why.
func TestWaitReadyInLineForGPU(t *testing.T) {
	old := readyTimeout
	readyTimeout = 150 * time.Millisecond
	defer func() { readyTimeout = old }()
	e := newEnv(t)
	id := e.f.AddSandbox("archived")
	start := time.Now()
	e.f.On("GET /api/v1/sandboxes/"+id, func(w http.ResponseWriter, r *http.Request) {
		sb := map[string]any{"id": id, "state": "provisioning", "gpuQueuePlace": 2, "statusMessage": "in line, place 2"}
		if time.Since(start) > 500*time.Millisecond {
			sb = map[string]any{"id": id, "state": "ready"}
		}
		clienttest.OK(w, "sandbox.info", map[string]any{"sandbox": sb})
	})
	if r := e.run("resume", id, "--json=false"); r.code != 0 || !strings.Contains(r.out, "ready") || !strings.Contains(r.err, "place 2") {
		t.Fatalf("exit %d %q %q", r.code, r.out, r.err)
	}
}
