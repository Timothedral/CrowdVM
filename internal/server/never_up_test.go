package server_test

import (
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// The disk of a new sandbox whose guest never answered goes, the sandbox stays
// with its error and can start afresh. Any doubt keeps the disk.
func TestNeverUpKeepsNoDisk(t *testing.T) {
	const msg = "boot timeout: guest agent not healthy after 3m0s"
	for name, c := range map[string]struct {
		change  string
		neverUp bool // what the node says
		gone    bool
	}{
		"never up":                    {"", true, true},
		"the node is not sure":        {"", false, false},
		"the server saw it answer":    {`UPDATE sandboxes SET extra=json_remove(extra,'$.neverUp') WHERE id=?`, true, false},
		"it was ready once":           {`UPDATE sandboxes SET first_boot_done=1 WHERE id=?`, true, false},
		"it has a save":               {`UPDATE sandboxes SET head_snapshot_id='snap_x' WHERE id=?`, true, false},
		"it starts again (not error)": {`UPDATE sandboxes SET state='provisioning' WHERE id=?`, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			env := servertest.New(t)
			node := env.StartNode(servertest.NodeOptions{BootError: msg})
			key := env.AdminKey
			id := createSandbox(t, env, key, nil)
			env.WaitState(key, id, "error")
			if c.change != "" {
				set(t, env, c.change, id)
			}
			st, ok := node.VM(id)
			if !ok {
				t.Fatal("the machine is gone already")
			}
			st.State, st.Error, st.NeverUp = proto.VMError, msg, c.neverUp
			env.S.ReconcileVMNow(node.ID, st)
			has := func() bool { _, ok := node.VM(id); return ok }
			if !c.gone {
				time.Sleep(300 * time.Millisecond)
				if !has() {
					t.Fatal("the disk was erased")
				}
				return
			}
			env.Eventually("disk erased", func() bool { return !has() })
			time.Sleep(300 * time.Millisecond) // heartbeats without the machine
			r := env.Do(key, "GET", "/api/v1/sandboxes/"+id, nil)
			if r.Str("sandbox.state") != "error" || r.Str("sandbox.error") != msg {
				t.Fatalf("the sandbox afterwards: %s", r)
			}
			if r := env.Do(key, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status != 202 {
				t.Fatalf("resume: %s", r)
			}
			env.Eventually("booted afresh", func() bool {
				spec, ok := node.Spec(id)
				return ok && spec.Guest.Boot == proto.BootCreate && spec.ParentID == ""
			})
		})
	}
}
