package server_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

func TestSchedulerPlacement(t *testing.T) {
	env := servertest.New(t)
	key := env.AdminKey
	if r := env.Do(key, "POST", "/api/v1/sandboxes", nil); r.Status != 503 || r.Code() != "out_of_capacity" || r.Get("error.details.retryAfterSeconds") == nil || r.Header.Get("Retry-After") == "" {
		t.Fatalf("no nodes: %s", r)
	}
	gpuBench := &proto.Benchmark{Tier: "gold", Score: 800, Categories: map[string]string{"cpu": "high", "gpu": "high"},
		GPUs: []proto.GPUInfo{{Vendor: "nvidia", Model: "RTX"}, {Vendor: "other", Model: "ASPEED Graphics Family", Driver: "ast"}}}
	small := env.StartNode(servertest.NodeOptions{Name: "small", Capacity: proto.Capacity{VCPU: 4, MemoryMiB: 8192, DiskGiB: 200, MaxSandboxes: 4}, Labels: map[string]string{"zone": "a"}})
	gpu := env.StartNode(servertest.NodeOptions{Name: "gpu", Capacity: proto.Capacity{VCPU: 32, MemoryMiB: 131072, DiskGiB: 2000}, Bench: gpuBench, Labels: map[string]string{"zone": "b"},
		PassthroughGPUs: []proto.PassthroughGPU{{Address: "0000:01:00.0", Vendor: "nvidia", Model: "RTX"}}})

	place := func(body map[string]any) (string, string) {
		t.Helper()
		r := env.Do(key, "POST", "/api/v1/sandboxes", body)
		if r.Status != 202 {
			t.Fatalf("create %v: %s", body, r)
		}
		return r.Str("sandbox.id"), r.Str("sandbox.nodeId")
	}
	if _, n := place(map[string]any{"placement": map[string]any{"gpu": true}}); n != gpu.ID {
		t.Fatalf("gpu placement on %s", n)
	}
	if _, n := place(map[string]any{"placement": map[string]any{"labels": map[string]string{"zone": "a"}}, "type": "small"}); n != small.ID {
		t.Fatalf("label placement on %s", n)
	}
	if _, n := place(map[string]any{"placement": map[string]any{"minTier": "gold"}}); n != gpu.ID {
		t.Fatalf("tier placement on %s", n)
	}
	if _, n := place(map[string]any{"placement": map[string]any{"node": "small"}, "type": "small"}); n != small.ID {
		t.Fatalf("pinned placement on %s", n)
	}
	// xlarge (16 vCPU) only fits the big node; spread prefers emptier nodes anyway.
	if _, n := place(map[string]any{"type": "xlarge"}); n != gpu.ID {
		t.Fatalf("xlarge on %s", n)
	}
	// Impossible requirement.
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"placement": map[string]any{"labels": map[string]string{"zone": "z"}}}); r.Status != 503 || r.Str("error.details.reason") != "no_matching_node" {
		t.Fatalf("no match: %s", r)
	}
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"placement": map[string]any{"minTier": "diamond"}}); r.Code() != "invalid_placement" {
		t.Fatalf("bad tier: %s", r)
	}
	// The small node is full for default (4 vCPU) after 2 small sandboxes -> goes to gpu, until pinned.
	// Without failFast the sandbox waits for capacity (SIZE-011).
	waiting := ""
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"placement": map[string]any{"node": "small"}}); r.Status != 202 || r.Str("sandbox.state") != "provisioning" ||
		r.Str("sandbox.nodeId") != "" || r.Get("sandbox.waitingForCapacity") != true {
		t.Fatalf("full node: %s", r)
	} else {
		waiting = r.Str("sandbox.id")
	}
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"placement": map[string]any{"node": "small"}, "failFast": true}); r.Status != 503 || r.Code() != "no_ready_machine" {
		t.Fatalf("failFast: %s", r)
	}
	// The pool view.
	r := env.Do(key, "GET", "/api/v1/nodes", nil)
	if r.Status != 200 || r.Str("summary.online") != "2" || len(r.Get("nodes").([]any)) != 2 {
		t.Fatalf("nodes: %s", r)
	}
	// gpus counts the GPUs a sandbox can get (passed through), not every
	// detected display device such as the board's BMC VGA (issue #25).
	for _, n := range r.Get("nodes").([]any) {
		n := n.(map[string]any)
		if want := map[string]float64{small.ID: 0, gpu.ID: 1}[n["id"].(string)]; n["gpus"] != want {
			t.Fatalf("node %s gpus = %v, want %v", n["name"], n["gpus"], want)
		}
	}
	if r := env.Do(key, "GET", "/api/v1/nodes/"+small.ID, nil); r.Str("node.reserved.vcpu") != "4" || r.Str("node.free.vcpu") != "0" {
		t.Fatalf("node detail: %s", r)
	}
	// Disabled nodes get nothing.
	if r := env.Do(key, "PATCH", "/api/v1/nodes/"+gpu.ID, map[string]any{"disabled": true}); r.Status != 200 {
		t.Fatalf("disable: %s", r)
	}
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "small"}); r.Status != 202 || r.Str("sandbox.nodeId") != "" {
		t.Fatalf("disabled node used: %s", r)
	} else {
		other := r.Str("sandbox.id")
		env.Do(key, "DELETE", "/api/v1/sandboxes/"+other, nil, "X-CrowdVM-Confirm-Delete: "+other)
	}
	// Room on the small node: the waiting sandbox is placed and boots.
	// Free the small node: delete everything placed there (any state; the
	// fake node may still be booting them).
	r = env.Do(key, "GET", "/api/v1/sandboxes", nil)
	for _, sb := range r.Get("sandboxes").([]any) {
		m := sb.(map[string]any)
		if m["nodeId"] == small.ID && m["id"] != waiting {
			env.Do(key, "DELETE", "/api/v1/sandboxes/"+m["id"].(string), nil, "X-CrowdVM-Confirm-Delete: "+m["id"].(string))
		}
	}
	if r := env.WaitState(key, waiting, "ready"); r.Str("sandbox.nodeId") != small.ID {
		t.Fatalf("waiting sandbox placed on %s", r.Str("sandbox.nodeId"))
	}
}

func TestSchedulerLocality(t *testing.T) {
	env := servertest.New(t)
	key := env.AdminKey
	a := env.StartNode(servertest.NodeOptions{Name: "a"})
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.WaitState(key, id, "archived")
	// A second, emptier node joins; the resume still prefers a (has the snapshot).
	b := env.StartNode(servertest.NodeOptions{Name: "b", Capacity: proto.Capacity{VCPU: 64, MemoryMiB: 262144, DiskGiB: 4000}})
	r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	if r.Status != 202 || r.Str("sandbox.nodeId") != a.ID {
		t.Fatalf("resume locality: %s", r)
	}
	env.WaitState(key, id, "ready")
	if b.Called("POST /v1/vms") {
		t.Fatal("b should not be used")
	}
	// Without capacity on a, the resume moves to b and pulls the chain.
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.WaitState(key, id, "archived")
	if r := env.Do(key, "PATCH", "/api/v1/nodes/"+a.ID, map[string]any{"disabled": true}); r.Status != 200 {
		t.Fatal(r)
	}
	r = env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil)
	if r.Status != 202 || r.Str("sandbox.nodeId") != b.ID {
		t.Fatalf("resume elsewhere: %s", r)
	}
	env.WaitState(key, id, "ready")
	if !b.Called("POST /v1/snapshots/") {
		t.Fatal("b did not fetch the snapshot chain")
	}
	spec, _ := b.Spec(id)
	if !b.HasSnapshot(spec.ParentID) {
		t.Fatal("parent not on b")
	}
}

// A boot that waits for a large disk does not run into the boot timeout.
func TestSlowDiskDownloadKeepsItsBoot(t *testing.T) {
	defer server.SetChainTouch(20 * time.Millisecond)()
	// Its own Reap would hit the moment before the boot says so again.
	env := servertest.New(t, func(c *server.Config) { c.ReaperInterval = time.Hour })
	key := env.AdminKey
	a := env.StartNode(servertest.NodeOptions{Name: "a"})
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.WaitState(key, id, "archived")
	env.StartNode(servertest.NodeOptions{Name: "b", FetchDelay: 2 * time.Second})
	env.Do(key, "PATCH", "/api/v1/nodes/"+a.ID, map[string]any{"disabled": true})
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status != 202 {
		t.Fatal(r)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := env.S.DB.Exec(`UPDATE sandboxes SET updated_at=updated_at-? WHERE id=?`, time.Hour.Milliseconds(), id); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	env.S.Reap()
	env.WaitState(key, id, "ready")
}

func TestSchedulerLiveLoad(t *testing.T) {
	env := servertest.New(t)
	key := env.AdminKey
	cpcty := proto.Capacity{VCPU: 16, MemoryMiB: 65536, DiskGiB: 1000, MaxSandboxes: 20}
	busy := env.StartNode(servertest.NodeOptions{Name: "busy", Capacity: cpcty})
	calm := env.StartNode(servertest.NodeOptions{Name: "calm", Capacity: cpcty})
	idle := func(cpu float64, availMiB int) *proto.HostLoad {
		return &proto.HostLoad{CPUBusy: cpu, MemTotalMiB: 65536, MemAvailMiB: availMiB}
	}
	// The owner of "busy" runs a build: new sandboxes go to "calm".
	busy.SetLoad(idle(0.97, 60000))
	calm.SetLoad(idle(0.10, 60000))
	for i := 0; i < 2; i++ {
		r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "small"})
		if r.Status != 202 || r.Str("sandbox.nodeId") != calm.ID {
			t.Fatalf("placed on a hot host: %s", r)
		}
	}
	if r := env.Do(key, "GET", "/api/v1/nodes/"+busy.ID, nil); r.Get("node.load.hot") != true || r.Get("node.load.cpuBusy") == nil {
		t.Fatalf("node load: %s", r)
	}
	// "calm" is now short of memory: a hot host beats one that cannot take it.
	calm.SetLoad(idle(0.10, 600))
	r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "small"})
	if r.Status != 202 || r.Str("sandbox.nodeId") != busy.ID {
		t.Fatalf("hot host as the last resort: %s", r)
	}
	// Both short of memory: the request waits for room.
	busy.SetLoad(idle(0.97, 600))
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "small", "failFast": true}); r.Status != 503 {
		t.Fatalf("no host with memory: %s", r)
	}
}

// A node whose disk stalls everything (issue 23) shows free CPU and memory:
// its I/O pressure makes it hot, and new sandboxes go elsewhere.
func TestSchedulerIOPressure(t *testing.T) {
	env := servertest.New(t)
	key := env.AdminKey
	strong := &proto.Benchmark{Tier: "gold", Score: 2000}
	disk := env.StartNode(servertest.NodeOptions{Name: "disk", Bench: strong})
	calm := env.StartNode(servertest.NodeOptions{Name: "calm"})
	full := 12.0
	disk.SetLoad(&proto.HostLoad{CPUBusy: 0.1, MemTotalMiB: 65536, MemAvailMiB: 60000, IOFullPressure: &full})
	calm.SetLoad(&proto.HostLoad{CPUBusy: 0.1, MemTotalMiB: 65536, MemAvailMiB: 60000})
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "small"}); r.Status != 202 || r.Str("sandbox.nodeId") != calm.ID {
		t.Fatalf("placed on a node with a saturated disk: %s", r)
	}
	if r := env.Do(key, "GET", "/api/v1/nodes/"+disk.ID, nil); r.Get("node.load.hot") != true || r.Get("node.load.ioFullPressure") != 12.0 {
		t.Fatalf("node load: %s", r)
	}
}

// Boots that keep timing out on one node back it off: the next sandbox
// boots elsewhere instead of losing another 3 minutes there (issue 23).
func TestSchedulerBootTimeoutBackoff(t *testing.T) {
	env := servertest.New(t)
	key := env.AdminKey
	slow := env.StartNode(servertest.NodeOptions{Name: "slow", Bench: &proto.Benchmark{Tier: "gold", Score: 2000},
		BootError: "boot timeout: guest agent not healthy after 3m0s"})
	ok := env.StartNode(servertest.NodeOptions{Name: "ok"})
	for i := 0; i < 2; i++ {
		r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "small"})
		if r.Status != 202 || r.Str("sandbox.nodeId") != slow.ID {
			t.Fatalf("boot %d: %s", i, r)
		}
		env.WaitState(key, r.Str("sandbox.id"), "error")
	}
	time.Sleep(200 * time.Millisecond) // the timeout is recorded right after the sandbox turns error
	// A dropped session does not clear the record.
	slow.Disconnect()
	env.WaitFor(key, "/api/v1/nodes/"+slow.ID, "node.online", 5*time.Second, "false")
	if err := slow.Connect(); err != nil {
		t.Fatal(err)
	}
	env.WaitFor(key, "/api/v1/nodes/"+slow.ID, "node.online", 5*time.Second, "true")
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "small"}); r.Status != 202 || r.Str("sandbox.nodeId") != ok.ID {
		t.Fatalf("placed on the node where boots time out: %s", r)
	}
	// A busy CPU only slows a boot down: still better than a likely timeout.
	ok.SetLoad(&proto.HostLoad{CPUBusy: 0.95, MemTotalMiB: 65536, MemAvailMiB: 60000})
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "small"}); r.Status != 202 || r.Str("sandbox.nodeId") != ok.ID {
		t.Fatalf("a node where boots time out beat a busy one: %s", r)
	}
}

// One sandbox that never boots says nothing about its node: however often it
// is resumed there, new sandboxes still go to that node.
func TestSchedulerBrokenSandboxKeepsNode(t *testing.T) {
	env := servertest.New(t)
	key := env.AdminKey
	// No heartbeats between the boots: one that still lists the failed machine
	// can reach the server during the next resume and fail that too.
	a := env.StartNode(servertest.NodeOptions{Name: "a", HeartbeatInterval: time.Minute})
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.WaitState(key, id, "archived")
	for i := 0; i < 3; i++ {
		if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status != 202 {
			t.Fatalf("resume %d: %s", i, r)
		}
		env.WaitState(key, id, "ready")
		a.SetVMState(id, proto.VMError, false, "boot timeout: guest agent not healthy after 3m0s")
		env.WaitState(key, id, "error")
		time.Sleep(200 * time.Millisecond) // the timeout is recorded right after the sandbox turns error
	}
	b := env.StartNode(servertest.NodeOptions{Name: "b"})
	b.SetLoad(&proto.HostLoad{CPUBusy: 0.97, MemTotalMiB: 65536, MemAvailMiB: 60000})
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "small"}); r.Status != 202 || r.Str("sandbox.nodeId") != a.ID {
		t.Fatalf("a broken sandbox backed its node off: %s", r)
	}
}

// A busy node that holds the sandbox's newest snapshot still gets its
// resume, even one where boots timed out: moving the disk through the server costs more.
func TestSchedulerHotNodeKeepsLocality(t *testing.T) {
	env := servertest.New(t)
	key := env.AdminKey
	a := env.StartNode(servertest.NodeOptions{Name: "a"})
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.WaitState(key, id, "archived")
	for i := 0; i < 2; i++ { // backed off as well
		other := createSandbox(t, env, key, nil)
		env.WaitState(key, other, "ready")
		a.SetVMState(other, proto.VMError, false, "boot timeout: guest agent not healthy after 3m0s")
		env.WaitState(key, other, "error")
	}
	time.Sleep(200 * time.Millisecond) // the timeout is recorded right after the sandbox turns error
	b := env.StartNode(servertest.NodeOptions{Name: "b", Bench: &proto.Benchmark{Tier: "platinum", Score: 1000}})
	a.SetLoad(&proto.HostLoad{CPUBusy: 0.97, MemTotalMiB: 65536, MemAvailMiB: 60000})
	b.SetLoad(&proto.HostLoad{CPUBusy: 0.05, MemTotalMiB: 65536, MemAvailMiB: 60000})
	if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status != 202 || r.Str("sandbox.nodeId") != a.ID {
		t.Fatalf("resume left its snapshot: %s", r)
	}
	// A new sandbox has no snapshot anywhere: the cool node gets it.
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "small"}); r.Status != 202 || r.Str("sandbox.nodeId") != b.ID {
		t.Fatalf("new sandbox on the hot node: %s", r)
	}
}

// fitsNow tells an agent how many sandboxes of each size it can start now.
func TestLimitsFitsNow(t *testing.T) {
	env := servertest.New(t)
	key := env.AdminKey
	fits := func() map[string]string {
		t.Helper()
		r := env.Do(key, "GET", "/api/v1/limits", nil)
		out := map[string]string{}
		for _, ty := range []string{"small", "default", "large", "xlarge"} {
			for i := 0; i < 4; i++ {
				if r.Str(fmt.Sprintf("machineTypes.%d.type", i)) == ty {
					out[ty] = r.Str(fmt.Sprintf("machineTypes.%d.fitsNow", i))
				}
			}
		}
		return out
	}
	if f := fits(); f["small"] != "0" || f["xlarge"] != "0" {
		t.Fatalf("no nodes: %v", f)
	}
	n := env.StartNode(servertest.NodeOptions{Name: "n", Capacity: proto.Capacity{VCPU: 16, MemoryMiB: 65536, DiskGiB: 1000, MaxSandboxes: 20}})
	if f := fits(); f["small"] != "8" || f["default"] != "4" || f["large"] != "2" || f["xlarge"] != "1" {
		t.Fatalf("empty node: %v", f)
	}
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "large"}); r.Status != 202 {
		t.Fatalf("create: %s", r)
	}
	if f := fits(); f["small"] != "4" || f["large"] != "1" || f["xlarge"] != "0" {
		t.Fatalf("after a large: %v", f)
	}
	// A busy host is no place to send extra work to, but still the last resort.
	n.SetLoad(&proto.HostLoad{CPUBusy: 0.99, MemTotalMiB: 65536, MemAvailMiB: 60000})
	if f := fits(); f["small"] != "0" {
		t.Fatalf("hot host: %v", f)
	}
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "small", "failFast": true}); r.Status != 202 {
		t.Fatalf("create on the only node, a hot one: %s", r)
	}
	// A host short of memory takes nothing new.
	n.SetLoad(&proto.HostLoad{CPUBusy: 0.1, MemTotalMiB: 65536, MemAvailMiB: 600})
	if f := fits(); f["small"] != "0" {
		t.Fatalf("host low on memory: %v", f)
	}
}

// A full node with no running VMs advertises zero disk, not unlimited disk.
func TestSchedulerFullDiskWithoutVMs(t *testing.T) {
	env := servertest.New(t)
	key := env.AdminKey
	full := env.StartNode(servertest.NodeOptions{Name: "full", Capacity: proto.Capacity{VCPU: 16, MemoryMiB: 65536, MaxSandboxes: 20}})
	r := env.Do(key, "GET", "/api/v1/limits", nil)
	if r.Status != 200 {
		t.Fatalf("limits: %s", r)
	}
	for i, mt := range r.Get("machineTypes").([]any) {
		if r.Str(fmt.Sprintf("machineTypes.%d.fitsNow", i)) != "0" {
			t.Fatalf("full node reports room: %v", mt)
		}
	}
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"failFast": true}); r.Status != 503 || r.Code() != "no_ready_machine" {
		t.Fatalf("full node picked: %s", r)
	}
	room := env.StartNode(servertest.NodeOptions{Name: "room"})
	id := createSandbox(t, env, key, map[string]any{"failFast": true})
	if r := env.WaitState(key, id, "ready"); r.Str("sandbox.nodeId") != room.ID {
		t.Fatalf("placed on full node: %s", r)
	}
	if full.Called("POST /v1/vms") {
		t.Fatal("full node was asked to boot a sandbox")
	}
}

// A refused create names the largest size that would start now and that the
// admin's size policy allows.
func TestNoReadyMachineNamesWhatFits(t *testing.T) {
	env := servertest.New(t)
	env.StartNode(servertest.NodeOptions{Name: "a", Capacity: proto.Capacity{VCPU: 8, MemoryMiB: 16 << 10, DiskGiB: 4000, MaxSandboxes: 200}})
	u, key := env.NewUser("fits", false)
	refused := func(fits any) {
		t.Helper()
		r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"type": "large", "failFast": true})
		if r.Status != 503 || r.Get("error.details.fitsNow") != fits || fits != nil && !strings.Contains(r.Str("message"), "--type "+fits.(string)) {
			t.Fatalf("want %v: %s", fits, r)
		}
	}
	createSandbox(t, env, key, nil)
	refused("default")
	if r := env.Do(env.AdminKey, "PUT", "/api/v1/admin/policies/"+u.Username, map[string]any{"allowedSizes": []string{"small", "large"}}); r.Status != 200 {
		t.Fatalf("policy: %s", r)
	}
	refused("small")
	createSandbox(t, env, env.AdminKey, nil)
	refused(nil)
}
