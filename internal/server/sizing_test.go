package server_test

import (
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

const gib = int64(1) << 30

func TestSizeHints(t *testing.T) {
	g := &histGuest{FakeGuest: servertest.NewFakeGuest(), export: map[string]proto.HistoryExport{}}
	env := servertest.New(t)
	env.StartNode(servertest.NodeOptions{Guest: g, Capacity: proto.Capacity{VCPU: 64, MemoryMiB: 256 << 10, DiskGiB: 4000, MaxSandboxes: 20}})
	key, project := env.AdminKey, "0123456789abcdef0123456789abcdef"

	// used creates a sandbox that ran for a while and reported ex.
	used := func(size, project string, ran time.Duration, ex proto.HistoryExport) (id string, hint any) {
		t.Helper()
		r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": size, "project": project})
		if id = r.Str("sandbox.id"); id == "" {
			t.Fatalf("create: %s", r)
		}
		env.WaitState(key, id, "ready")
		g.mu.Lock()
		g.export[id] = ex
		g.mu.Unlock()
		if _, err := env.S.DB.Exec(`UPDATE sandbox_runs SET started_at=started_at-? WHERE sandbox_id=?`, ran.Milliseconds(), id); err != nil {
			t.Fatal(err)
		}
		return id, r.Get("sizeHint")
	}
	memory := func(id string) map[string]any {
		t.Helper()
		m, _ := env.Do(key, "GET", "/api/v1/sandboxes/"+id+"/usage", nil).Get("memory").(map[string]any)
		return m
	}
	small := proto.HistoryExport{MemoryPeakBytes: 28 * gib / 10}

	a, hint := used("8c10g", project, time.Hour, small)
	if hint != nil {
		t.Errorf("a hint without earlier sandboxes: %v", hint)
	}
	if m := memory(a); m["peakGB"] != 2.8 || m["bookedGB"] != 10.0 || m["suggestedType"] != "8c4g" {
		t.Errorf("used 2.8 of 10 GB: %v", m)
	}
	if b, _ := used("small", project, time.Hour, small); memory(b)["suggestedType"] != nil {
		t.Error("small was about right")
	}
	if b, _ := used("8c10g", "", 0, small); memory(b)["suggestedType"] != nil {
		t.Error("a short run says little")
	}
	if b, _ := used("4c12g", "", time.Hour, proto.HistoryExport{MemoryPeakBytes: 115 * gib / 10}); memory(b)["suggestedType"] != nil {
		t.Error("it needed what it booked")
	}

	// Two earlier ones of the project, and it stays with a deleted one.
	env.Do(key, "DELETE", "/api/v1/sandboxes/"+a, nil)
	c, hint := used("large", project, time.Hour, proto.HistoryExport{MemoryPeakBytes: 78 * gib / 10, OOMKills: 2})
	if h, _ := hint.(map[string]any); h["sandboxes"] != 2.0 || h["peakGB"] != 2.8 || h["bookedGB"] != 16.0 || h["suggestedType"] != "8c4g" {
		t.Errorf("hint for the project: %v", hint)
	}
	if m := memory(c); m["outOfMemory"] != nil || m["suggestedType"] != "8c11g" {
		t.Errorf("a container that hit its own limit: %v", m)
	}
	if _, hint := used("large", "fedcba9876543210", 0, small); hint != nil {
		t.Errorf("a hint from another project: %v", hint)
	}

	// Out of RAM: more, also right after the start; never less than what was too small.
	d, _ := used("default", project, 0, proto.HistoryExport{MemoryPeakBytes: 79 * gib / 10, OOMKills: 1})
	if m := memory(d); m["outOfMemory"] != true || m["suggestedType"] != "4c16g" {
		t.Errorf("out of RAM: %v", m)
	}
}
