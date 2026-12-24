package server_test

import (
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// Nodes that refuse a create although the server saw room there do not end it, nor
// keep it from a node with room that scores lower.
func TestRefusedCreateReachesTheNodeWithRoom(t *testing.T) {
	for _, failFast := range []bool{true, false} {
		env := servertest.New(t)
		key := env.AdminKey
		var full []*servertest.FakeNode
		for _, name := range []string{"a", "b"} {
			n := env.StartNode(servertest.NodeOptions{Name: name, Bench: &proto.Benchmark{Tier: "gold", Score: 5000}})
			for range 20 {
				n.RefuseNext("POST /v1/vms", 503, map[string]any{"code": "out_of_capacity", "message": "not enough free disk (0.0 GiB usable, 10 GiB kept free)"})
			}
			full = append(full, n)
		}
		c := env.StartNode(servertest.NodeOptions{Name: "c"})
		start := time.Now()
		id := createSandbox(t, env, key, map[string]any{"failFast": failFast})
		env.WaitState(key, id, "ready")
		if sb, _ := env.S.SandboxByID(id); sb.NodeID != c.ID {
			t.Fatalf("placed on %s, want c", sb.NodeID)
		}
		for _, n := range full {
			if !n.Called("POST /v1/vms") {
				t.Fatal("a or b was not asked: the test proves nothing")
			}
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("failFast %v: took %s", failFast, d)
		}
	}
}

// A sandbox that waits for much room does not hold up a small one behind it.
func TestBigWaiterLetsSmallOnesPass(t *testing.T) {
	env := servertest.New(t)
	key := env.AdminKey
	env.StartNode(servertest.NodeOptions{Name: "a", Capacity: proto.Capacity{VCPU: 16, MemoryMiB: 65536, DiskGiB: 4000, MaxSandboxes: 20}})
	first, second := createSandbox(t, env, key, map[string]any{"type": "large"}), createSandbox(t, env, key, map[string]any{"type": "large"})
	env.WaitState(key, first, "ready")
	env.WaitState(key, second, "ready")
	big := createSandbox(t, env, key, map[string]any{"type": "xlarge"})
	small := createSandbox(t, env, key, map[string]any{"type": "small"})
	env.Do(key, "DELETE", "/api/v1/sandboxes/"+first, nil, "X-CrowdVM-Confirm-Delete: "+first)
	env.WaitState(key, small, "ready")
	if r := env.Do(key, "GET", "/api/v1/sandboxes/"+big, nil); r.Get("sandbox.waitingForCapacity") != true {
		t.Fatalf("the big one: %s", r)
	}
}
