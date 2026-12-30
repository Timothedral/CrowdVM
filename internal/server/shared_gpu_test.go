package server_test

import (
	"strings"
	"testing"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// placement.sharedGpu: Vulkan goes only to a node that shares it, OpenGL to any
// that shares a GPU, several sandboxes at once, and the node is told.
func TestSharedGPUPlacement(t *testing.T) {
	env := servertest.New(t)
	room := proto.Capacity{VCPU: 8, MemoryMiB: 32768, DiskGiB: 500, MaxSandboxes: 8}
	env.StartNode(servertest.NodeOptions{Name: "plain", Capacity: proto.Capacity{VCPU: 64, MemoryMiB: 1 << 18, DiskGiB: 4000}})
	env.StartNode(servertest.NodeOptions{Name: "own", Capacity: room, PassthroughGPUs: []proto.PassthroughGPU{{Address: "0000:01:00.0"}}})
	win := env.StartNode(servertest.NodeOptions{Name: "win", Capacity: room, SharedGPU: &proto.SharedGPU{Model: "Intel"}})
	create := func(placement map[string]any) *servertest.Resp {
		t.Helper()
		return env.Do(env.AdminKey, "POST", "/api/v1/sandboxes", map[string]any{"placement": placement, "failFast": true, "type": "small"})
	}
	if r := create(map[string]any{"sharedGpu": "vulkan"}); r.Status != 503 || !strings.Contains(r.String(), "win: shares its GPU for OpenGL only") {
		t.Fatalf("vulkan without a node for it: %s", r)
	}
	if r := create(map[string]any{"sharedGpu": "opengl"}); r.Status != 202 || r.Str("sandbox.nodeId") != win.ID {
		t.Fatalf("opengl: %s", r)
	}
	linux := env.StartNode(servertest.NodeOptions{Name: "linux", Capacity: room, SharedGPU: &proto.SharedGPU{Vulkan: true}})
	for range 2 {
		r := create(map[string]any{"sharedGpu": "vulkan"})
		if r.Status != 202 || r.Str("sandbox.nodeId") != linux.ID {
			t.Fatalf("vulkan: %s", r)
		}
		env.Eventually("the node is told", func() bool {
			spec, ok := linux.Spec(r.Str("sandbox.id"))
			return ok && spec.SharedGPU == "vulkan" && !spec.GPU
		})
	}
	for _, p := range []map[string]any{{"sharedGpu": "cuda"}, {"sharedGpu": "vulkan", "gpu": true}} {
		if r := create(p); r.Status != 400 || r.Code() != "invalid_placement" {
			t.Errorf("%v: %s", p, r)
		}
	}
	if r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes", map[string]any{"spare": true, "placement": map[string]any{"sharedGpu": "opengl"}}); r.Code() != "invalid_spare" {
		t.Errorf("spare with a gpu: %s", r)
	}
	// Every GPU of its own is taken: the answer names the shared one.
	if r := create(map[string]any{"gpu": true}); r.Status != 202 {
		t.Fatalf("own gpu: %s", r)
	}
	if r := create(map[string]any{"gpu": true, "node": "own"}); r.Status != 503 || r.Get("error.details.fitsSharedGpu") != true || !strings.Contains(r.String(), "--shared-gpu and without --node") {
		t.Errorf("no hint at a shared gpu: %s", r)
	}
}
