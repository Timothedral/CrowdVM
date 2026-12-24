package server

import (
	"testing"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// Only the owner of the traffic, or somebody who can open the sandbox anyway,
// gets it through their node, and only where websites see no other address.
func TestOwnNodeEgress(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, m := range []string{"alice", "bob"} {
		if _, err := s.DB.Exec(`INSERT INTO users(id,username,created_at) VALUES(?,?,1)`, m, m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.Exec(`INSERT INTO orgs(id,name,owner_id,created_at) VALUES('acme','acme','alice',1)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"alice", "bob"} {
		if _, err := s.DB.Exec(`INSERT INTO org_members(org_id,user_id,role,joined_at) VALUES('acme',?,'member',1)`, m); err != nil {
			t.Fatal(err)
		}
	}
	node := func(owner string, mod func(*Node)) *Node {
		n := &Node{OwnerID: owner, RemoteAddr: "192.168.1.5", Info: proto.NodeInfo{LANAddrs: []string{"10.9.9.9", "192.168.1.5"}}}
		n.Info.Bench.Network.Internet = "reachable"
		if mod != nil {
			mod(n)
		}
		return n
	}
	for _, c := range []struct {
		name string
		sb   Sandbox
		n    *Node
		want bool
	}{
		{"own node", Sandbox{OwnerID: "alice"}, node("alice", nil), true},
		{"IPv4 in IPv6", Sandbox{OwnerID: "alice"}, node("alice", func(n *Node) { n.RemoteAddr = "::ffff:192.168.1.5" }), true},
		{"somebody else's node", Sandbox{OwnerID: "alice"}, node("carol", nil), false},
		{"nobody's node", Sandbox{}, node("", nil), false},
		{"private, on a colleague's node", Sandbox{OwnerID: "alice", OrgID: "acme", Visibility: "private"}, node("bob", nil), false},
		{"private, on the own node", Sandbox{OwnerID: "alice", OrgID: "acme", Visibility: "private"}, node("alice", nil), true},
		{"shared, on a colleague's node", Sandbox{OwnerID: "alice", OrgID: "acme", Visibility: "shared"}, node("bob", nil), true},
		{"shared to look at only", Sandbox{OwnerID: "alice", OrgID: "acme", Visibility: "shared", HoldsCreatorLogins: true}, node("bob", nil), false},
		{"shared, on a stranger's node", Sandbox{OwnerID: "alice", OrgID: "acme", Visibility: "shared"}, node("carol", nil), false},
		{"another site (public address)", Sandbox{OwnerID: "alice"}, node("alice", func(n *Node) { n.RemoteAddr = "203.0.113.7" }), false},
		{"behind NAT or a VPN", Sandbox{OwnerID: "alice"}, node("alice", func(n *Node) { n.RemoteAddr = "10.8.0.2" }), false},
		{"Tailscale", Sandbox{OwnerID: "alice"}, node("alice", func(n *Node) { n.RemoteAddr, n.Info.LANAddrs = "100.101.1.2", []string{"100.101.1.2"} }), false},
		{"older node", Sandbox{OwnerID: "alice"}, node("alice", func(n *Node) { n.Info.LANAddrs = nil }), false},
		{"node without internet", Sandbox{OwnerID: "alice"}, node("alice", func(n *Node) { n.Info.Bench.Network.Internet = "unreachable" }), false},
	} {
		if got := s.ownNodeEgress(&c.sb, c.n); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	s.Cfg.NoOwnNodeEgress = true
	if s.ownNodeEgress(&Sandbox{OwnerID: "alice"}, node("alice", nil)) {
		t.Error("turned off, but used")
	}
}
