package server

import (
	"testing"

	"github.com/crowdvm/crowdvm/internal/proto"
)

func TestSameNetwork(t *testing.T) {
	n := func(remote string, lan ...string) *Node {
		return &Node{RemoteAddr: remote, Info: proto.NodeInfo{LANAddrs: lan}}
	}
	for _, c := range []struct {
		name string
		a, b *Node
		want bool
	}{
		{"one LAN", n("192.168.1.5", "192.168.1.5"), n("192.168.1.6", "192.168.1.6"), true},
		{"one LAN, connected over a VPN", n("100.64.0.1", "10.1.1.5"), n("100.64.0.2", "10.1.1.6"), true},
		{"two subnets behind one NAT", n("203.0.113.7", "10.1.1.5"), n("203.0.113.7", "10.1.2.6"), true},
		{"two sites", n("203.0.113.7", "10.1.1.5"), n("203.0.113.8", "192.168.1.6"), false},
		{"only their Docker bridges look alike", n("203.0.113.7", "10.1.1.5", "172.17.0.1"), n("203.0.113.8", "172.17.0.1"), false},
		{"unknown", n(""), n(""), false},
	} {
		if got := sameNetwork(c.a, c.b); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
