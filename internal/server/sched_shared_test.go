package server_test

import (
	"strings"
	"testing"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

func load(busy, spare float64) *proto.HostLoad {
	return &proto.HostLoad{CPUBusy: busy, CPUSpare: spare, MemTotalMiB: 65536, MemAvailMiB: 60000}
}

// A node whose vCPUs are all booked but idle takes ordinary sandboxes, unasked.
func TestIdleCPUTakesOrdinarySandboxes(t *testing.T) {
	env, n, create := spareEnv(t, servertest.NodeOptions{SharedCPU: true}) // 8 vCPUs, 32 GB, 3 sandboxes
	now := map[string]any{"failFast": true}
	n.SetLoad(load(0.1, 0))
	booked := create("8c4g", now).Str("sandbox.id")
	env.WaitState(env.AdminKey, booked, "ready")
	if s, _ := n.Spec(booked); s.SharedCPU {
		t.Fatal("free vCPUs were not booked")
	}
	// Its work may not show in the load yet.
	if r := create("4c4g", now); r.Status != 503 || !strings.Contains(r.String(), "0 of 8 vCPUs free, 4 needed, and too little of its CPU is idle (10% in use, 8 vCPUs just started)") {
		t.Fatalf("right after another start: %s", r)
	}
	env.S.ForgetPlacements()
	if r := env.Do(env.AdminKey, "GET", "/api/v1/limits", nil); r.Str("machineTypes.0.type") != "small" || r.Str("machineTypes.0.fitsNow") != "2" { // 3 sandboxes at most
		t.Fatalf("fitsNow leaves idle CPU out: %s", r)
	}
	r := create("4c4g", now)
	if r.Status != 202 || r.Get("sandbox.sharedCpu") != true || r.Get("sandbox.placement.spare") != nil || r.Get("sandbox.snapshots") != true {
		t.Fatalf("idle CPU is not used: %s", r)
	}
	id := r.Str("sandbox.id")
	env.WaitState(env.AdminKey, id, "ready")
	if s, _ := n.Spec(id); !s.SharedCPU || s.Spare || s.NoSnapshots {
		t.Fatalf("spec: %+v", s)
	}
	if u := env.S.Reserved(n.ID); u.VCPU != 8 || u.MemoryMiB != 8192 || u.VMs != 2 {
		t.Fatalf("booked: %+v", u)
	}
	// Together they have at most as many vCPUs as the node lends.
	env.S.ForgetPlacements()
	if r := create("8c4g", now); r.Status != 503 || !strings.Contains(r.String(), "sandboxes with 4 more vCPUs share its CPU already") {
		t.Fatalf("too many share the CPU: %s", r)
	}
	// Resumed when vCPUs are free, it books them.
	for _, id := range []string{id, booked} {
		env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
		env.WaitState(env.AdminKey, id, "archived")
	}
	if r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes/"+id+"/resume", now); r.Status >= 300 {
		t.Fatal(r)
	}
	if r := env.WaitState(env.AdminKey, id, "ready"); r.Get("sandbox.sharedCpu") != nil {
		t.Fatalf("free vCPUs were not booked: %s", r)
	}
}

func TestBusyCPUTakesNoMore(t *testing.T) {
	now := map[string]any{"failFast": true}
	for name, c := range map[string]struct {
		o    servertest.NodeOptions
		load *proto.HostLoad
		size string
		want int
	}{
		"half of what it asks is idle": {servertest.NodeOptions{SharedCPU: true}, load(0.5, 0), "8c4g", 202},
		"less than half":               {servertest.NodeOptions{SharedCPU: true}, load(0.6, 0), "8c4g", 503},
		"spare sandboxes make way":     {servertest.NodeOptions{SharedCPU: true}, load(0.3, 0.7), "8c4g", 202},
		"busy":                         {servertest.NodeOptions{SharedCPU: true}, load(0.95, 0), "1c4g", 503},
		"busy since a moment ago":      {servertest.NodeOptions{SharedCPU: true}, load(1, 0), "4c4g", 503},
		"load not known":               {servertest.NodeOptions{SharedCPU: true}, nil, "1c4g", 503},
		"node too old":                 {servertest.NodeOptions{}, load(0, 0), "1c4g", 503},
		"RAM is never lent twice":      {servertest.NodeOptions{SharedCPU: true}, load(0, 0), "1c30g", 503},
	} {
		t.Run(name, func(t *testing.T) {
			env, n, create := spareEnv(t, c.o)
			env.WaitState(env.AdminKey, create("8c4g", now).Str("sandbox.id"), "ready")
			env.S.ForgetPlacements()
			if c.load != nil {
				n.SetLoad(load(0, 0))
			}
			n.SetLoad(c.load)
			if r := create(c.size, now); r.Status != c.want {
				t.Fatalf("got %d, want %d: %s", r.Status, c.want, r)
			}
		})
	}
}

// Free vCPUs come first, but not those of a host that is busy anyway.
func TestFreeVCPUsComeBeforeIdleCPU(t *testing.T) {
	env := servertest.New(t)
	start := func(name string, vcpu int) *servertest.FakeNode {
		return env.StartNode(servertest.NodeOptions{Name: name, SharedCPU: true, Capacity: proto.Capacity{VCPU: vcpu, MemoryMiB: 65536, DiskGiB: 4000, MaxSandboxes: 9}})
	}
	create := func(body map[string]any) string {
		r := env.Do(env.AdminKey, "POST", "/api/v1/sandboxes", body)
		if r.Status != 202 {
			t.Fatal(r)
		}
		env.WaitState(env.AdminKey, r.Str("sandbox.id"), "ready")
		return r.Str("sandbox.id")
	}
	full, free := start("full", 8), start("free", 8)
	full.SetLoad(load(0, 0))
	free.SetLoad(load(0.7, 0))
	create(map[string]any{"type": "8c4g", "placement": map[string]any{"node": "full"}})
	env.S.ForgetPlacements()
	if _, ok := free.VM(create(map[string]any{"type": "2c4g"})); !ok {
		t.Fatal("not on the node with free vCPUs")
	}
	free.SetLoad(load(0.99, 0))
	free.SetLoad(load(0.99, 0)) // the server smooths it
	if _, ok := full.VM(create(map[string]any{"type": "2c4g"})); !ok {
		t.Fatal("on the busy node, next to an idle one")
	}
}

// A spare sandbox that just started makes way: its vCPUs do not count.
func TestStartingSpareMakesWay(t *testing.T) {
	env, n, create := spareEnv(t, servertest.NodeOptions{SharedCPU: true, Spare: true})
	now := map[string]any{"failFast": true}
	n.SetLoad(load(0, 0))
	env.WaitState(env.AdminKey, create("8c4g", now).Str("sandbox.id"), "ready")
	env.S.ForgetPlacements()
	env.WaitState(env.AdminKey, create("8c4g", map[string]any{"spare": true}).Str("sandbox.id"), "ready")
	if r := create("8c4g", now); r.Status != 202 {
		t.Fatalf("refused: %s", r)
	}
}

// The node knows what its machine books, whatever the server placed last.
func TestTheNodeSaysWhoSharesTheCPU(t *testing.T) {
	env, n, create := spareEnv(t, servertest.NodeOptions{SharedCPU: true})
	id := create("8c4g", nil).Str("sandbox.id")
	env.WaitState(env.AdminKey, id, "ready")
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET extra=json_set(extra,'$.sharedCpu',json('true')) WHERE id=?`, id)
	if u := env.S.Reserved(n.ID); u.VCPU != 0 {
		t.Fatalf("%+v", u)
	}
	n.SetVMState(id, proto.VMRunning, true, "")
	env.Eventually("the vCPUs are booked again", func() bool { return env.S.Reserved(n.ID).VCPU == 8 })

	// Not while it boots: that report is of the machine before.
	n.SetVMState(id, proto.VMRunning, false, "")
	_, _ = env.S.DB.Exec(`UPDATE sandboxes SET state='provisioning', extra=json_set(extra,'$.sharedCpu',json('true')) WHERE id=?`, id)
	env.S.ReconcileVMNow(n.ID, proto.VMStatus{SandboxID: id, State: proto.VMRunning})
	if u := env.S.Reserved(n.ID); u.VCPU != 0 {
		t.Fatalf("a late report changed the boot: %+v", u)
	}
}

func TestNoLateWarningsOfDeletedSandboxes(t *testing.T) {
	env, _, create := spareEnv(t, servertest.NodeOptions{})
	id := create("1c4g", nil).Str("sandbox.id")
	env.WaitState(env.AdminKey, id, "ready")
	count := func() (n int) {
		_ = env.S.DB.QueryRow(`SELECT COUNT(*) FROM notices WHERE sandbox_id=?`, id).Scan(&n)
		return n
	}
	env.S.NotifyLate(id, "disk_usage_95")
	if count() != 1 {
		t.Fatal("no warning for a live sandbox")
	}
	_, _ = env.S.DB.Exec(`DELETE FROM notices; UPDATE sandboxes SET deleted_at=1 WHERE id=?`, id)
	env.S.NotifyLate(id, "disk_usage_95")
	if count() != 0 {
		t.Fatal("a warning after it was deleted")
	}
	env.S.NotifyLate(id, "security_ticket_reused")
	if count() != 1 {
		t.Fatal("no security notice")
	}
}
