package cli

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/crowdvm/crowdvm/internal/client/clienttest"
)

// Issue #19: --fleet on new and api-key create sends the fleet scope.
func TestFleetFlag(t *testing.T) {
	e := newEnv(t)
	e.mustRun("new", "--fleet", "prefix=farm-,label=job=7,max=4,vcpus=16,ttl=8h")
	got := reqBody(t, e.f.Find("POST", "/api/v1/sandboxes"))["fleet"].(map[string]any)
	if got["namePrefix"] != "farm-" || got["labels"].(map[string]any)["job"] != "7" || got["maxActive"] != 4.0 || got["maxVcpus"] != 16.0 || got["ttl"] != "8h" {
		t.Fatalf("fleet %v", got)
	}
	for spec, want := range map[string]string{"max=4": "needs prefix", "prefix=a,max=x": "wants a number", "size=3": "unknown key", "label=job": "label=KEY=VALUE"} {
		if r := e.run("new", "--fleet", spec); r.code == 0 || !strings.Contains(r.err, want) {
			t.Fatalf("--fleet %s: %d %s", spec, r.code, r.err)
		}
	}

	// A 0.1.3 server ignores the field: the sandbox exists, without a fleet.
	e.f.On("POST /api/v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		sb := map[string]any{"id": "bx_old1", "state": "provisioning"}
		res := map[string]any{"status": "provisioning", "sandbox": sb}
		if b, _ := io.ReadAll(r.Body); strings.Contains(string(b), `"count":2`) {
			res["sandboxes"] = []any{sb, map[string]any{"id": "bx_old2", "state": "provisioning"}}
		}
		w.WriteHeader(202)
		clienttest.OK(w, "sandbox.created", res)
	})
	const tooOld = "too old for --fleet"
	if r := e.run("new", "--fleet", "prefix=farm-", "--json=false"); r.code != 1 || r.out != "bx_old1\n" || !strings.Contains(r.err, tooOld) ||
		!strings.Contains(r.err, "sandbox bx_old1 was created with an ordinary key") || strings.Contains(r.err, "ready") {
		t.Fatalf("old server: %d %q %q", r.code, r.out, r.err)
	}
	if r := e.run("new", "--fleet", "prefix=farm-", "--json"); r.code != 1 || !strings.Contains(r.out, `"event":"created","id":"bx_old1"`) ||
		!strings.Contains(r.out, `"code":"not_supported"`) || !strings.Contains(r.out, tooOld) {
		t.Fatalf("old server, json: %d %q", r.code, r.out)
	}
	if r := e.run("new", "--fleet", "prefix=farm-", "--from", "snap", "--count", "2", "--json=false"); r.code != 1 || !strings.Contains(r.out, "bx_old2") || !strings.Contains(r.err, tooOld) {
		t.Fatalf("old server, count: %d %q %q", r.code, r.out, r.err)
	}
	if r := e.run("new", "--no-wait"); r.code != 0 {
		t.Fatalf("old server, no fleet: %d %q", r.code, r.err)
	}

	var body string
	e.f.On("POST /api/v1/api-keys/scoped", func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 4096)
		n, _ := r.Body.Read(b)
		body = string(b[:n])
		w.WriteHeader(201)
		clienttest.OK(w, "api_key.created", map[string]any{"apiKey": map[string]any{"id": "key_1"}, "secret": "cvm_x"})
	})
	e.mustRun("api-key", "create", "farm", "--fleet", "prefix=farm-")
	if !strings.Contains(body, `"fleet":{"namePrefix":"farm-"}`) {
		t.Fatalf("key body %s", body)
	}
	if r := e.run("api-key", "create", "farm", "--fleet", "prefix=farm-", "--preset", "ci"); r.code == 0 || !strings.Contains(r.err, "cannot be combined") {
		t.Fatalf("fleet with preset: %d %s", r.code, r.err)
	}
}
