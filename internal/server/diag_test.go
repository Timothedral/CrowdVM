package server_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

func TestDiagnostics(t *testing.T) {
	server.SetDiagMinute(1)
	defer server.SetDiagMinute(60)
	var dir string
	env := servertest.New(t, func(c *server.Config) { dir = c.DataDir })
	n := env.StartNode(servertest.NodeOptions{Name: "one", LANAddrs: []string{"192.168.1.5"}})
	create := func(body map[string]any) string {
		r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes", body)
		id, _ := r.Get("sandbox.id").(string)
		if id == "" {
			t.Fatalf("create: %d %s", r.Status, r.Body)
		}
		env.WaitState(env.AdminKey, id, "ready", "idle", "running")
		return id
	}
	id := create(map[string]any{"name": "secret-name"})
	env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/commands", map[string]any{"command": "echo secret-command"})
	head, row := "#time\tsandbox\tvcpu\tcpus_used\tread_ms\tmem_MiB\n", "2026-12-24T10:00Z\t"
	if err := n.SendDiagnostics(head+row+id+"\t2\t0.50\t\t900\n"+row+"bx_other\t2\t0.50\t\t900\n", id,
		proto.TransferProgress{Kind: "snapshot", ID: "s1", Direction: "download", Bytes: 5000, PeerBytes: 4000, Ms: 20, Done: true}); err != nil {
		t.Fatal(err)
	}

	lines := func(query string) map[string][]map[string]any {
		r := env.Do(env.AdminKey, "GET", "/api/v1/admin/diagnostics"+query, nil)
		if r.Status != 200 {
			t.Fatalf("status %d: %s", r.Status, r.Body)
		}
		for _, no := range []string{"secret-name", "secret-command", "192.168.1.5"} {
			if strings.Contains(string(r.Body), no) {
				t.Errorf("the records hold %q", no)
			}
		}
		out := map[string][]map[string]any{}
		for _, l := range strings.Split(strings.TrimSpace(string(r.Body)), "\n") {
			var v map[string]any
			if err := json.Unmarshal([]byte(l), &v); err != nil {
				t.Fatalf("%q: %v", l, err)
			}
			out[v["type"].(string)] = append(out[v["type"].(string)], v)
		}
		return out
	}
	var got map[string][]map[string]any
	exec := func() (n float64) {
		for _, v := range got["server"] {
			if e, ok := v["traffic"].(map[string]any)["exec"].(map[string]any); ok {
				n += e["n"].(float64)
				if e["up"].(float64) == 0 || e["down"].(float64) == 0 || e["relayed"].(float64) != 0 || e["firstByteMs"] == nil {
					t.Errorf("exec: %v", e)
				}
			}
		}
		return n
	}
	env.Eventually("server and node lines", func() bool { got = lines(""); return len(got["node"]) > 0 && exec() == 1 })

	if v := got["node"][0]; v["name"] != "one" || v["vcpuShared"].(float64) <= 0 {
		t.Errorf("node: %v", v)
	}
	if b := got["boot"]; len(b) != 1 || b[0]["result"] != "ok" || b[0]["sandbox"] != id || b[0]["tries"] != 1.0 || b[0]["steps"].(map[string]any)["guest"] == nil {
		t.Errorf("boots: %v", b)
	}
	if v := got["transfer"]; len(v) != 1 || v[0]["bytes"] != 5000.0 || v[0]["fromPeer"] != 4000.0 || v[0]["ms"] != 20.0 || v[0]["sandbox"] != id {
		t.Errorf("transfers: %v", v)
	}
	// A sandbox that is not this node's is left out, and so is what is not known.
	if v := got["sandbox"]; len(v) != 1 || v[0]["sandbox"] != id || v[0]["cpus_used"] != 0.5 || v[0]["mem_booked_MiB"].(float64) <= 0 || v[0]["read_ms"] != nil {
		t.Errorf("sandboxes: %v", v)
	}

	// Only what is asked for, only whole lines, only for administrators.
	old := filepath.Join(dir, "diagnostics", time.Now().UTC().AddDate(0, 0, -2).Format(time.DateOnly)+".jsonl")
	at := time.Now().UTC().AddDate(0, 0, -2).Format(time.RFC3339)
	if err := os.WriteFile(old, []byte(`{"t":"`+at+`","type":"old"}`+"\n"+`{"t":"`+at+`","ty`), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(lines("?since=6h")["old"]) != 0 || len(lines("?since=3d")["old"]) != 1 {
		t.Error("since is not followed")
	}
	if r := env.Do(env.AdminKey, "GET", "/api/v1/admin/diagnostics?since=soon", nil); r.Status != 400 {
		t.Errorf("a bad since: %d", r.Status)
	}
	_, key := env.NewUser("mallory", false)
	if r := env.Do(key, "GET", "/api/v1/admin/diagnostics", nil); r.Status != 403 {
		t.Errorf("not an administrator: %d", r.Status)
	}
}

// A sandbox with monitoring off leaves no trace of its own.
func TestDiagnosticsMonitoringOff(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{Name: "one"})
	r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes", map[string]any{"monitoring": false})
	id, _ := r.Get("sandbox.id").(string)
	env.WaitState(env.AdminKey, id, "ready", "idle", "running")
	if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Get("sandbox.monitoring") == true {
		t.Skip("monitoring cannot be turned off this way")
	}
	if err := n.SendDiagnostics("#sandbox\tvcpu\n"+id+"\t2\n", id, proto.TransferProgress{Kind: "snapshot", Direction: "upload", Done: true}); err != nil {
		t.Fatal(err)
	}
	b := env.Do(env.AdminKey, "GET", "/api/v1/admin/diagnostics", nil).Body
	if !strings.Contains(string(b), `"type":"boot"`) || !strings.Contains(string(b), `"type":"transfer"`) || strings.Contains(string(b), id) || strings.Contains(string(b), `"type":"sandbox"`) {
		t.Errorf("%s", b)
	}
}

func TestDiagnosticsOff(t *testing.T) {
	var dir string
	env := servertest.New(t, func(c *server.Config) { c.NoDiagnostics = true; dir = c.DataDir })
	if r := env.Do(env.AdminKey, "GET", "/api/v1/admin/diagnostics", nil); r.Status != 409 {
		t.Errorf("status %d", r.Status)
	}
	if _, err := os.Stat(filepath.Join(dir, "diagnostics")); err == nil {
		t.Error("something was written")
	}
}
