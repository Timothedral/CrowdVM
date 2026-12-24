package guest

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/crowdvm/crowdvm/internal/proto"
)

func TestAllowRules(t *testing.T) {
	got := allowRules("udp", []string{"192.0.2.7:27015", "198.51.100.0/24", "203.0.113.9", "[2001:db8::1]:53", "junk"})
	want := [][]string{
		{"-d", "192.0.2.7", "-p", "udp", "--dport", "27015"},
		{"-d", "198.51.100.0/24", "-p", "udp"},
		{"-d", "203.0.113.9", "-p", "udp"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

// With EgressNode public TCP and UDP leave through the NIC; private addresses,
// --egress-allow and DNS still go through the server.
func TestEgressChains(t *testing.T) {
	has := func(chain [][]string, rule string) int {
		return slices.IndexFunc(chain, func(r []string) bool { return strings.Join(r, " ") == rule })
	}
	const all, out = "-p tcp -j REDIRECT --to-ports 15001", "-p tcp -j RETURN"
	const noUDP = "-p udp -m addrtype ! --dst-type LOCAL -j REJECT --reject-with icmp-port-unreachable"
	nat, filter, _ := egressChains(proto.GuestConfig{EgressServer: []string{"203.0.113.9:22"}})
	if has(nat, out) >= 0 || has(nat, all) != len(nat)-1 || has(filter, noUDP) < 0 {
		t.Fatalf("through the server: %v %v", nat, filter)
	}
	nat, filter, _ = egressChains(proto.GuestConfig{EgressNode: true, EgressServer: []string{"203.0.113.9:22"}})
	direct := has(nat, out)
	if direct != len(nat)-2 || has(nat, all) != len(nat)-1 || has(filter, noUDP) >= 0 {
		t.Fatalf("through the node: %v %v", nat, filter)
	}
	for _, r := range []string{
		"-d 203.0.113.9 -p tcp --dport 22 -j REDIRECT --to-ports 15001", "-d 10.0.0.0/8 -p tcp -j REDIRECT --to-ports 15001",
		"-d 100.64.0.0/10 -p tcp -j REDIRECT --to-ports 15001", "-p udp --dport 53 -j REDIRECT --to-ports 15053", "-p tcp --dport 53 -j REDIRECT --to-ports 15053",
	} {
		if i := has(nat, r); i < 0 || i > direct {
			t.Errorf("rule %q at %d, public traffic leaves at %d", r, i, direct)
		}
	}
}
