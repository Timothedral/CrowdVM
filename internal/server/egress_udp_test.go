package server_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// Issue 8: --egress-allow-udp reaches the node's kill switch, which then
// relays UDP to those destinations (and only those).
func TestEgressAllowUDPReachesNode(t *testing.T) {
	list := []string{"192.0.2.7:27015", "198.51.100.0/24"}
	env := servertest.New(t, func(c *server.Config) { c.EgressAllowUDP = list })
	node := env.StartNode(servertest.NodeOptions{GuestChannel: true})
	key := env.AdminKey
	id := createSandbox(t, env, key, nil)
	env.WaitState(key, id, "ready")
	sp, _ := node.Spec(id)
	if sp.Net == nil || !slices.Contains(sp.Net.Deny, "0.0.0.0/0") || !slices.Equal(sp.Net.UDP, list) {
		t.Fatalf("net policy: %+v", sp.Net)
	}
}

// A sandbox on its owner's node of this site may reach public addresses from
// there, but nothing private; the next boot decides again.
func TestOwnNodeEgressReachesNode(t *testing.T) {
	env := servertest.New(t)
	node := env.StartNode(servertest.NodeOptions{GuestChannel: true})
	key := env.AdminKey
	denied := func(when string, want ...string) {
		t.Helper()
		id := createSandbox(t, env, key, nil)
		env.WaitState(key, id, "ready")
		sp, _ := node.Spec(id)
		if sp.Net == nil || !sp.Net.NoDNS || !slices.Equal(sp.Net.Deny, want) {
			t.Fatalf("%s: net policy %+v", when, sp.Net)
		}
	}
	denied("node of an unknown site", "0.0.0.0/0")
	if _, err := env.S.DB.Exec(`UPDATE nodes SET remote_addr='192.168.1.5', info=json_set(info,'$.lanAddrs',json('["192.168.1.5"]'),'$.benchmark.network.internet','reachable') WHERE id=?`, node.ID); err != nil {
		t.Fatal(err)
	}
	denied("own node", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16")
	if r := env.Do(key, "GET", "/api/v1/nodes", nil); bytes.Contains(r.Body, []byte("lanAddrs")) {
		t.Fatalf("the node list shows LAN addresses: %s", r)
	}
	if _, err := env.S.DB.Exec(`UPDATE nodes SET owner_id=NULL WHERE id=?`, node.ID); err != nil {
		t.Fatal(err)
	}
	denied("no longer the owner's", "0.0.0.0/0")
}
