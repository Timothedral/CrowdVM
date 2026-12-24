package node

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

func shorten[T any](t *testing.T, p *T, v T) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestPeerTransfer: a layer another node holds comes from there, checked
// against the server's sha256, and from the server when the peer fails.
func TestPeerTransfer(t *testing.T) {
	shorten(t, &peerLANAddrs, func() []string { return []string{"127.0.0.1"} })
	port := freePort(t)
	holder := start(t, func(c *Config) { c.PeerPort = port })
	h := start(t, nil)
	h.srv.putImage("img1", []byte("base"))
	h.drv.store.ImportImage("img1", tempFile(t, []byte("base")))
	holder.drv.store.ImportImage("img1", tempFile(t, []byte("base")))

	const size = 9 << 20
	data := func(seed uint64) []byte {
		b := make([]byte, size)
		r := rand.NewChaCha8([32]byte{byte(seed)})
		r.Read(b)
		return b
	}
	// offer makes the server name the holder for every blob, as handleBlobPeers does.
	offer := func(edit func(*proto.Peer)) {
		h.srv.mu.Lock()
		h.srv.peers = func(kind, id string) proto.PeerOffer {
			h.srv.mu.Lock()
			b := h.srv.blobs[kind+"/"+id]
			h.srv.mu.Unlock()
			tok := strings.Repeat("t", 40) + id
			_, body := call(t, holder.sess, "POST", "/v1/peer/grant", proto.PeerGrant{Kind: kind, ID: id, Size: int64(len(b.data)), Token: tok})
			var out struct{ Pin string }
			json.Unmarshal(body, &out)
			p := proto.Peer{NodeID: "n1", Addrs: []string{"127.0.0.1:" + strconv.Itoa(port)}, Pin: out.Pin, Token: tok}
			if edit != nil {
				edit(&p)
			}
			return proto.PeerOffer{Size: int64(len(b.data)), SHA256: b.sha, Peers: []proto.Peer{p}}
		}
		h.srv.served = 0
		h.srv.mu.Unlock()
		h.node.mu.Lock()
		clear(h.node.peerDown)
		h.node.mu.Unlock()
	}
	fetch := func(id string, want []byte) int64 {
		t.Helper()
		if err := h.node.PullSnapshot(context.Background(), id); err != nil {
			t.Fatal(id, err)
		}
		p, _ := h.drv.store.SnapshotPath(id)
		if got, _ := os.ReadFile(p); !bytes.Equal(got, want) {
			t.Fatalf("%s: wrong content (%d bytes)", id, len(got))
		}
		h.srv.mu.Lock()
		defer h.srv.mu.Unlock()
		return h.srv.served
	}
	// hold puts a layer on the server and the holder's copy of it on the holder.
	hold := func(id string, b, held []byte) {
		h.srv.putSnapshot(proto.SnapshotRef{ID: id, ImageID: "img1"}, b)
		if err := holder.drv.store.ImportSnapshot(proto.SnapshotRef{ID: id, ImageID: "img1"}, tempFile(t, held)); err != nil {
			t.Fatal(err)
		}
	}

	// The holder's import rewrote the header.
	good := data(1)
	held := bytes.Clone(good)
	copy(held[500:], "/another/parent.qcow2")
	hold("snap_peer", good, held)
	offer(nil)
	if n := fetch("snap_peer", good); n != peerHead {
		t.Fatalf("the server sent %d bytes, want the first %d only", n, peerHead)
	}

	// The peer has another file than the server: not accepted.
	bad := data(2)
	evil := bytes.Clone(bad)
	evil[size/2] ^= 1
	hold("snap_evil", bad, evil)
	offer(nil)
	if n := fetch("snap_evil", bad); n != size+peerHead {
		t.Fatalf("after a wrong file the server sent %d", n)
	}

	// A file of another size is refused by the holder, without sending it.
	odd := data(3)
	hold("snap_odd", odd, odd[:size-1])
	offer(nil)
	if n := fetch("snap_odd", odd); n != size {
		t.Fatalf("another layout: the server sent %d", n)
	}

	// Another machine answers on the address: it never sees the token.
	pin := data(4)
	hold("snap_pin", pin, pin)
	offer(func(p *proto.Peer) { p.Pin = certPin([]byte("another")) })
	if n := fetch("snap_pin", pin); n != size {
		t.Fatalf("wrong certificate: the server sent %d", n)
	}
	h.node.mu.Lock()
	down := time.Until(h.node.peerDown["n1"]) > 0
	h.node.mu.Unlock()
	if !down {
		t.Fatal("an unreachable peer is asked again at once")
	}

	// A firewall drops everything (nothing accepts): a short wait, then the server.
	shorten(t, &peerDialTimeout, 100*time.Millisecond)
	fw := data(5)
	hold("snap_fw", fw, fw)
	silent, _ := net.Listen("tcp", "127.0.0.1:0")
	defer silent.Close()
	offer(func(p *proto.Peer) { p.Addrs = []string{silent.Addr().String()} })
	if n := fetch("snap_fw", fw); n != size {
		t.Fatalf("firewall: the server sent %d", n)
	}
	peerDialTimeout = time.Second

	// The peer goes silent half-way: the rest comes from the server.
	shorten(t, &peerWindow, 300*time.Millisecond)
	cut := data(6)
	hold("snap_cut", cut, cut)
	offer(func(p *proto.Peer) { p.Addrs = []string{cutProxy(t, p.Addrs[0], size/2)} })
	if n := fetch("snap_cut", cut); n < size/3 || n > size*2/3 {
		t.Fatalf("a cut transfer: the server sent %d of %d", n, size)
	}

	// An older server knows no peers.
	old := data(7)
	hold("snap_old", old, old)
	h.srv.mu.Lock()
	h.srv.peers, h.srv.served = nil, 0
	h.srv.mu.Unlock()
	if n := fetch("snap_old", old); n != size {
		t.Fatalf("older server: it sent %d", n)
	}
}

// TestPeerPortClosed: the port is open only while a token is valid, serves
// nobody without one, and stays closed when the owner turned it off.
func TestPeerPortClosed(t *testing.T) {
	shorten(t, &peerLANAddrs, func() []string { return []string{"127.0.0.1"} })
	port := freePort(t)
	addr := "127.0.0.1:" + strconv.Itoa(port)
	h := start(t, func(c *Config) { c.PeerPort = port })
	open := func() bool {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			c.Close()
		}
		return err == nil
	}
	if open() {
		t.Fatal("open without a grant")
	}
	h.drv.store.ImportSnapshot(proto.SnapshotRef{ID: "s1"}, tempFile(t, bytes.Repeat([]byte("x"), 100<<10)))
	tok := strings.Repeat("a", 40)
	pin, err := h.node.GrantPeer(proto.PeerGrant{Kind: "snapshot", ID: "s1", Size: 100 << 10, Token: tok})
	if err != nil || !open() {
		t.Fatal("not open", err)
	}
	p := proto.Peer{Addrs: []string{addr}, Pin: pin, Token: "guess"}
	if _, err := openPeer(context.Background(), p, 100<<10); !isStatus(err, http.StatusForbidden) {
		t.Fatalf("wrong token: %v", err)
	}
	p.Token = tok
	rc, err := openPeer(context.Background(), p, 100<<10)
	if err != nil {
		t.Fatal(err)
	}
	h.node.peers.mu.Lock()
	g := h.node.peers.grants[tok]
	g.until = time.Now().Add(-time.Second)
	h.node.peers.grants[tok] = g
	h.node.peers.mu.Unlock()
	h.node.expirePeers()
	if open() {
		t.Fatal("still open after the last grant")
	}
	if b, err := io.ReadAll(rc); err != nil || len(b) != 100<<10-peerHead {
		t.Fatalf("a download that had started was cut: %d %v", len(b), err)
	}
	h.node.cfgMu.Lock()
	h.node.cfg.PeerPort = -1
	h.node.cfgMu.Unlock()
	if _, err := h.node.GrantPeer(proto.PeerGrant{Kind: "snapshot", ID: "s1", Token: tok}); err == nil || open() {
		t.Fatal("served although turned off")
	}
}

func TestPeerPortConfig(t *testing.T) {
	c, _ := LoadConfig(t.TempDir())
	for _, x := range []struct {
		set, get string
		ok       bool
	}{{"9000", "9000", true}, {"off", "off", true}, {"70000", "", false}, {"x", "", false}} {
		if err := c.Set("peer-port", x.set); (err == nil) != x.ok {
			t.Errorf("set %s: %v", x.set, err)
		}
		if got, _ := c.Get("peer-port"); x.ok && got != x.get {
			t.Errorf("set %s: got %s", x.set, got)
		}
	}
}

func tempFile(t *testing.T, b []byte) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	f.Write(b)
	f.Close()
	return f.Name()
}

// cutProxy forwards one connection to addr and goes silent after n bytes.
func cutProxy(t *testing.T, addr string, n int64) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		up, err := net.Dial("tcp", addr)
		if err != nil {
			return
		}
		go io.Copy(up, c)
		io.CopyN(c, up, n)
		<-t.Context().Done()
		c.Close()
		up.Close()
	}()
	return ln.Addr().String()
}
