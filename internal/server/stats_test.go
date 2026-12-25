package server_test

import (
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

func TestStats(t *testing.T) {
	env, n, create := spareEnv(t, servertest.NodeOptions{Spare: true})
	n.SetLoad(&proto.HostLoad{CPUBusy: 0.25, CPUSpare: 0.125, MemTotalMiB: 32768, MemAvailMiB: 24576})
	id := create("4c8g", map[string]any{"ttlSeconds": 600}).Str("sandbox.id")
	env.WaitState(env.AdminKey, id, "ready")
	task := putTask(env, env.AdminKey, 1, 1, nil).Str("task.sandboxId")
	env.WaitState(env.AdminKey, task, "ready")

	now := time.Now()
	for i := range 3 { // later than what the server sampled itself, each minute only once
		at := now.Add(time.Duration(i+1) * time.Minute)
		env.S.SampleStats(at)
		env.S.SampleStats(at)
	}
	_, other := env.NewUser("other", false)
	r := env.Do(other, "GET", "/api/v1/stats?minutes=60", nil)
	if r.Status != 200 {
		t.Fatal(r)
	}
	points, ahead, nodes := r.Get("points").([]any), r.Get("ahead").([]any), r.Get("nodes").([]any)
	if len(points) < 3 || len(points) > 4 || len(nodes) != 1 {
		t.Fatalf("%d points of %d nodes: %s", len(points), len(nodes), r)
	}
	got, node := points[len(points)-1].(map[string]any), nodes[0].(map[string]any)
	threads := node["threads"].(float64)
	for k, want := range map[string]float64{"cpu": threads * 0.375, "cpuSpare": threads / 8, "vcpuBooked": 4, "memoryMiB": 8192, "sandboxes": 2, "tasks": 1} {
		if got[k] != want || node[k] != want {
			t.Errorf("%s: sampled %v, now %v, want %v", k, got[k], node[k], want)
		}
	}
	if r.Get("tasksStarted") != 1.0 || r.Get("started") != 2.0 || r.Get("waiting") != 0.0 {
		t.Errorf("counts: %s", r)
	}
	// The task's sandbox stops first (5 minutes), then the other one.
	if len(ahead) != 3 {
		t.Fatalf("ahead: %v", ahead)
	}
	if a, b := ahead[1].(map[string]any), ahead[2].(map[string]any); a["vcpuBooked"] != 4.0 || a["sandboxes"] != 1.0 || b["vcpuBooked"] != 0.0 || b["memoryBookedMiB"] != 0.0 {
		t.Errorf("ahead: %v", ahead)
	}

	if r := env.Do(other, "GET", "/api/v1/stats?minutes=10080&node="+n.ID, nil); r.Status != 200 || len(r.Get("points").([]any)) == 0 {
		t.Errorf("one node, a week: %s", r)
	}
	for q, want := range map[string]int{"minutes=1": 400, "minutes=x": 400, "minutes=10081": 400, "node=nope": 404} {
		if r := env.Do(other, "GET", "/api/v1/stats?"+q, nil); r.Status != want {
			t.Errorf("%s: %s", q, r)
		}
	}
	if r := env.Do("", "GET", "/api/v1/stats", nil); r.Status != 401 {
		t.Errorf("signed out: %s", r)
	}
}
