package node

import (
	"net"
	"net/netip"
)

// lanAddrs lists this machine's private IPv4 addresses on network cards that
// are up. Tunnels (WireGuard, Tailscale, tun) have no hardware address.
func lanAddrs() []string {
	var out []string
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || len(i.HardwareAddr) == 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, ad := range addrs {
			if n, ok := ad.(*net.IPNet); ok {
				if a, ok := netip.AddrFromSlice(n.IP); ok && a.Unmap().Is4() && a.IsPrivate() {
					out = append(out, a.Unmap().String())
				}
			}
		}
	}
	return out
}
