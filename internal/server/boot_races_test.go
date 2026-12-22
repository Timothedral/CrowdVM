package server_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// A returning node's machine is still being scrubbed when the server queues
// its boot again: the end of that scrub belongs to the old machine. It neither
// makes the waiting sandbox ready without a node nor ends its boot, and the
// next machine is scrubbed too.
func TestScrubEndsAfterRequeue(t *testing.T) {
	defer func(d time.Duration) { server.NodeFullBackoff = d }(server.NodeFullBackoff)
	server.NodeFullBackoff = time.Hour
	for _, fails := range []bool{false, true} {
		started, release := make(chan struct{}, 8), make(chan struct{})
		guest := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "internal/scrub") {
				started <- struct{}{}
				<-release
				if fails {
					http.Error(w, "gone", 502)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"scr_1","done":true}`))
				return
			}
			http.NotFound(w, r)
		})
		env := servertest.New(t)
		node := env.StartNode(servertest.NodeOptions{HeartbeatInterval: time.Hour, Guest: guest})
		key := env.AdminKey
		id := createSandbox(t, env, key, nil)
		env.WaitState(key, id, "ready")
		if _, err := env.S.DB.Exec(`UPDATE sandboxes SET state='provisioning', extra=json_set(extra,'$.securing',json('true'),'$.pendingScrub',json('{"id":"scr_1","sshKeys":true}')) WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		st, _ := node.VM(id)
		env.S.ReconcileVMNow(node.ID, st)
		<-started
		env.S.LoseBootAnswer(id)
		close(release)
		time.Sleep(1500 * time.Millisecond) // the scrub ends, or fails and is tried again
		var state, on string
		var queued, scrub bool
		if err := env.S.DB.QueryRow(`SELECT state, COALESCE(node_id,''), COALESCE(json_type(extra,'$.pendingBoot'),'null')<>'null', COALESCE(json_type(extra,'$.pendingScrub'),'null')<>'null' FROM sandboxes WHERE id=?`, id).Scan(&state, &on, &queued, &scrub); err != nil {
			t.Fatal(err)
		}
		var runs int
		_ = env.S.DB.QueryRow(`SELECT COUNT(*) FROM sandbox_runs WHERE sandbox_id=? AND ended_at IS NULL`, id).Scan(&runs)
		if runs != 0 {
			t.Errorf("scrub fails %v: metered without a machine", fails)
		}
		if state != "provisioning" || on != "" || !queued || !scrub {
			t.Errorf("scrub fails %v: state %s, node %q, queued %v, scrub pending %v", fails, state, on, queued, scrub)
		}
	}
}

// A queued boot goes to the node that came back with the machine of the lost
// one, before that node's first report. Reports while the boot removes that
// machine do not make the sandbox ready: the boot would stop there and leave it
// without a machine.
func TestReportOfMachineTheBootRemoves(t *testing.T) {
	env := servertest.New(t)
	node := env.StartNode(servertest.NodeOptions{HeartbeatInterval: time.Hour, RemoveDelay: 500 * time.Millisecond})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	old, _ := node.VM(id)
	if _, err := env.S.DB.Exec(`UPDATE sandboxes SET state='provisioning', node_id=NULL, extra=json_set(extra,'$.pendingBoot',json_object('kind','create','firstBoot',json('true'),'cleanup',?,'state','provisioning','deadline',?)) WHERE id=?`,
		node.ID, time.Now().Add(time.Hour).UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	env.Eventually("the boot removes the old machine", func() bool { return node.Called("DELETE /v1/vms/" + id) })
	env.S.ReconcileVMNow(node.ID, old) // the node lists it until it is gone
	time.Sleep(1200 * time.Millisecond)
	r := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil)
	if st, ok := node.VM(id); !ok || st.State != proto.VMRunning || bootsOf(node) != 2 || r.Str("sandbox.state") != "ready" {
		t.Fatalf("sandbox %s with machine %v (%s) after %d boots", r.Str("sandbox.state"), ok, st.State, bootsOf(node))
	}
}

// The node reported the machine of a boot (provisioned), then the answer to
// that boot is given up on: the sandbox waits for a node like any other. As
// provisioned nothing placed it, adopted its machine or timed it out.
func TestRequeueOfProvisionedSandboxIsPlaced(t *testing.T) {
	defer func(d time.Duration) { server.NodeFullBackoff = d }(server.NodeFullBackoff)
	server.NodeFullBackoff = 50 * time.Millisecond
	env := servertest.New(t)
	node := env.StartNode(servertest.NodeOptions{HeartbeatInterval: time.Hour})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	if _, err := env.S.DB.Exec(`UPDATE sandboxes SET state='provisioning' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	st, _ := node.VM(id)
	st.GuestReady = false // the guest is up and still clones its repositories
	env.S.ReconcileVMNow(node.ID, st)
	if s := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.state"); s != "provisioned" {
		t.Fatalf("state %s, want provisioned", s)
	}
	env.S.LoseBootAnswer(id)
	time.Sleep(1200 * time.Millisecond)
	r := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil)
	if r.Str("sandbox.state") != "ready" || r.Str("sandbox.nodeId") != node.ID {
		t.Fatalf("still waiting: %s", r)
	}
}

// A sandbox whose boot was queued again has no machine, so it is not metered.
func TestQueuedSandboxIsNotMetered(t *testing.T) {
	env := servertest.New(t)
	env.StartNode(servertest.NodeOptions{HeartbeatInterval: time.Hour})
	id := createSandbox(t, env, env.AdminKey, nil)
	env.WaitState(env.AdminKey, id, "ready")
	if _, err := env.S.DB.Exec(`UPDATE sandboxes SET state='provisioned' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	env.S.OpenRunAfterRequeue(id)
	runs := -1
	_ = env.S.DB.QueryRow(`SELECT COUNT(*) FROM sandbox_runs WHERE sandbox_id=? AND ended_at IS NULL`, id).Scan(&runs)
	if runs != 0 {
		t.Fatalf("%d open runs of a sandbox without a machine", runs)
	}
}
