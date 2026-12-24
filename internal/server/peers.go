package server

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

// peerMinSize: a smaller blob comes from the server sooner than from a peer
// that must be asked and reached first.
const peerMinSize = 4 << 20

// handleBlobPeers (GET /node/v1/blobs/{kind}/{id}/peers): the nodes on the
// asking node's network that hold a blob it may fetch, each told to serve it
// to the bearer of a new token. The list is empty when the node is to take the
// blob from the server.
func (s *Server) handleBlobPeers(w http.ResponseWriter, r *http.Request) {
	kind, id := r.PathValue("kind"), r.PathValue("id")
	n := nodeFrom(r)
	if n == nil || !s.mayFetch(n.ID, kind, id) {
		http.Error(w, "blob not found", 404)
		return
	}
	bi, err := s.Blobs.Stat(kind, id)
	if err != nil {
		http.Error(w, "blob not found", 404)
		return
	}
	offer := proto.PeerOffer{Size: bi.Size, SHA256: bi.SHA256, Peers: []proto.Peer{}}
	if me, err := s.NodeByID(n.ID); err == nil && bi.Size >= peerMinSize && bi.SHA256 != "" {
		asked := 0
		for _, h := range s.blobHolders(kind, id) {
			if h.ID == n.ID || h.Info.PeerPort <= 0 || !sameNetwork(me, h) {
				continue
			}
			if p, ok := s.grantPeer(r.Context(), h, proto.PeerGrant{Kind: kind, ID: id, Size: bi.Size, Token: randToken(32)}); ok {
				offer.Peers = append(offer.Peers, p)
			}
			if asked++; asked == 3 || len(offer.Peers) == 2 {
				break
			}
		}
	}
	writeRawJSON(w, 200, offer)
}

func (s *Server) grantPeer(ctx context.Context, h *Node, g proto.PeerGrant) (proto.Peer, bool) {
	p := proto.Peer{NodeID: h.ID, Token: g.Token}
	for _, a := range privateLANAddrs(h) {
		p.Addrs = append(p.Addrs, net.JoinHostPort(a.String(), strconv.Itoa(h.Info.PeerPort)))
	}
	c := s.nodes.get(h.ID)
	if c == nil || len(p.Addrs) == 0 {
		return p, false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var out struct {
		Pin string `json:"pin"`
	}
	if err := c.Do(ctx, "POST", "/v1/peer/grant", g, &out); err != nil || out.Pin == "" {
		s.Log.Info("a node cannot serve its peers", "node", h.ID, "err", err)
		return p, false
	}
	p.Pin = out.Pin
	return p, true
}

// blobHolders: the online nodes that hold a blob.
func (s *Server) blobHolders(kind, id string) []*Node {
	var out []*Node
	if kind == store.BlobSnapshot {
		for _, c := range s.holders(id) {
			if n, err := s.NodeByID(c.ID); err == nil {
				out = append(out, n)
			}
		}
		return out
	}
	rows, err := s.DB.Query(`SELECT ` + nodeCols + ` FROM nodes`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		if n, err := scanNode(rows); err == nil && slices.Contains(n.Info.Images, id) && s.nodes.get(n.ID) != nil {
			out = append(out, n)
		}
	}
	return out
}

// sameNetwork: a and b can probably reach each other's private addresses. They
// share a /24, or come to this server from the same address (one NAT). A wrong
// guess costs a node a second (see dialPeer in internal/node).
func sameNetwork(a, b *Node) bool {
	if a.RemoteAddr != "" && a.RemoteAddr == b.RemoteAddr {
		return true
	}
	for _, x := range privateLANAddrs(a) {
		for _, y := range privateLANAddrs(b) {
			// The same address on both is no shared network but e.g. each one's Docker bridge.
			if p, _ := x.Prefix(24); x != y && p.Contains(y) {
				return true
			}
		}
	}
	return false
}

// privateLANAddrs: only private addresses, whatever the node reported, and no
// more than a few: other nodes connect to them.
func privateLANAddrs(n *Node) []netip.Addr {
	var out []netip.Addr
	for _, v := range n.Info.LANAddrs {
		if a, err := netip.ParseAddr(v); err == nil && a.Is4() && a.IsPrivate() && len(out) < 8 {
			out = append(out, a)
		}
	}
	return out
}
