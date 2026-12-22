package cli

import (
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
