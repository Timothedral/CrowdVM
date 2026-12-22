package server_test

import (
	"testing"

	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// What a node says about holding a sandbox back is on the sandbox, and gone
// with the next heartbeat that does not say it.
func TestSandboxSlow(t *testing.T) {
	env := servertest.New(t)
	n := env.StartNode(servertest.NodeOptions{Name: "busy"})
	id := createSandbox(t, env, env.AdminKey, nil)
	env.WaitState(env.AdminKey, id, "ready")
	slow := func() string { return env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil).Str("sandbox.slow") }
	for _, why := range []string{"", "a disk read takes 180 ms", ""} {
		n.SetSlow(id, why)
		if got := slow(); got != why {
			t.Errorf("slow is %q, want %q", got, why)
		}
	}
}
