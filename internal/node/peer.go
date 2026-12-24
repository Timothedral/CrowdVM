package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/vm"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// Node-to-node transfers. A node that needs a layer or base image asks the
// server for it as before; when another online node on the same network holds
// it, the server names that node (proto.PeerOffer) and the bytes come from
// there, so they do not cross the server's uplink. The server stays the
// authority: it decides who may fetch, makes the token, and its sha256 decides
// whether the file is accepted. Whatever goes wrong with the peer, the download
// goes on from the server at the byte where the peer stopped.
//
// The holder listens on its private addresses only, and only while a token is
// valid. The TLS certificate is made at start and pinned by the server's offer.

// DefaultPeerPort is the TCP port a node serves its peers on.
const DefaultPeerPort = 8424

// peerHead: the first bytes always come from the server. An import points a
// layer at this node's own parent file, which rewrites the qcow2 header (its
// first cluster); the rest of the file is the same on every node.
const peerHead = 64 << 10

const peerGrantTTL = 2 * time.Minute // to start a download, not to finish it

// Tests shorten these.
var (
	peerDialTimeout = time.Second
	peerDownFor     = 10 * time.Minute // a peer that could not be reached is not tried again for this long
	peerWindow      = 10 * time.Second // a peer that sends less than peerMinBytes in this time is given up
	peerLANAddrs    = lanAddrs
)

const peerMinBytes = 10 << 20

var quietLog = log.New(io.Discard, "", 0) // port scans are not news

// PeerListen is the port for peers (0: this node serves none). Windows asks its
// owner about every new listener, so there it is off until they set a port.
func (c Config) PeerListen() int {
	switch {
	case c.PeerPort < 0, c.PeerPort == 0 && runtime.GOOS != "linux":
		return 0
	case c.PeerPort == 0:
		return DefaultPeerPort
	}
	return c.PeerPort
}

// ---------------------------------------------------------------------------
// The holder
// ---------------------------------------------------------------------------

type peerGrant struct {
	proto.PeerGrant
	until time.Time
}

type peerServer struct {
	mu     sync.Mutex
	grants map[string]peerGrant // by token
	cert   tls.Certificate
	pin    string
	lns    []net.Listener // open while grants are valid
}

// GrantPeer (POST /v1/peer/grant): the server lets the bearer of g.Token read
// one blob from this node. It returns the pin of this node's certificate.
func (n *Node) GrantPeer(g proto.PeerGrant) (string, error) {
	port := n.config().PeerListen()
	if port == 0 {
		return "", errors.New("this node serves no peers (peer-port is off)")
	}
	if len(g.Token) < 32 {
		return "", errors.New("token too short")
	}
	p := &n.peers
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pin == "" {
		cert, err := newPeerCert()
		if err != nil {
			return "", err
		}
		p.cert, p.pin, p.grants = cert, certPin(cert.Certificate[0]), map[string]peerGrant{}
	}
	if len(p.lns) == 0 {
		var err error
		for _, a := range peerLANAddrs() {
			ln, e := net.Listen("tcp", net.JoinHostPort(a, strconv.Itoa(port)))
			if e != nil {
				err = e
				continue
			}
			p.lns = append(p.lns, ln)
			srv := &http.Server{Handler: http.HandlerFunc(n.servePeer), ReadHeaderTimeout: 10 * time.Second, ErrorLog: quietLog}
			go srv.Serve(tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{p.cert}, MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}}))
		}
		if len(p.lns) == 0 {
			return "", fmt.Errorf("no private address to serve peers on: %w", errors.Join(err, errors.ErrUnsupported))
		}
	}
	p.grants[g.Token] = peerGrant{g, time.Now().Add(peerGrantTTL)}
	time.AfterFunc(peerGrantTTL+time.Second, n.expirePeers)
	return p.pin, nil
}

// expirePeers forgets old tokens and stops listening after the last one.
// Downloads that have started go on.
func (n *Node) expirePeers() {
	p := &n.peers
	p.mu.Lock()
	defer p.mu.Unlock()
	for t, g := range p.grants {
		if time.Now().After(g.until) {
			delete(p.grants, t)
		}
	}
	if len(p.grants) == 0 {
		for _, ln := range p.lns {
			ln.Close()
		}
		p.lns = nil
	}
}

func (n *Node) servePeer(w http.ResponseWriter, r *http.Request) {
	n.peers.mu.Lock()
	g, ok := n.peers.grants[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	n.peers.mu.Unlock()
	if !ok || time.Now().After(g.until) || r.Method != "GET" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	st := n.drv.Store()
	get := st.SnapshotPath
	if g.Kind == "image" {
		get = st.ImagePath
	}
	path, err := get(g.ID)
	if err != nil {
		http.Error(w, "not here", http.StatusNotFound)
		return
	}
	f, err := os.Open(path)
	if err == nil && g.Kind == "snapshot" && sizeOf(f) != g.Size {
		// The server stores a compacted copy (see UploadSnapshot): make it again.
		if c, ok := st.(vm.Compactor); ok {
			if cp, e := c.CompactSnapshot(g.ID, filepath.Join(n.cfg.DataDir, "tmp")); e == nil && cp != "" {
				defer os.Remove(cp)
				f.Close()
				f, err = os.Open(cp)
			}
		}
	}
	if err != nil {
		http.Error(w, "not here", http.StatusNotFound)
		return
	}
	defer f.Close()
	if sizeOf(f) != g.Size { // laid out differently here: of no use to the peer
		http.Error(w, "another layout", http.StatusConflict)
		return
	}
	n.log.Info("sending to a peer", "kind", g.Kind, "id", g.ID, "bytes", g.Size, "to", r.RemoteAddr)
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, f)
}

func sizeOf(f *os.File) int64 {
	fi, err := f.Stat()
	if err != nil {
		return -1
	}
	return fi.Size()
}

func newPeerCert() (tls.Certificate, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().AddDate(10, 0, 0)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, err
}

func certPin(der []byte) string {
	h := sha256.Sum256(der)
	return base64.StdEncoding.EncodeToString(h[:])
}

// ---------------------------------------------------------------------------
// The receiver
// ---------------------------------------------------------------------------

// peerBody reads a blob: its head from the server, the rest from a peer, and
// what the peer does not deliver from the server again.
type peerBody struct {
	n        *Node
	ctx      context.Context
	path     string // on the server
	size     int64
	peerID   string
	head     *bytes.Reader
	peer     io.ReadCloser // nil: given up
	server   io.ReadCloser
	off      int64
	fromPeer int64
	winAt    time.Time // the current peerWindow
	winBytes int64
}

// peerSource returns a reader for a blob another node on this network holds,
// its size and the server's sha256; nil when it is to come from the server.
func (n *Node) peerSource(ctx context.Context, kind, id string) (*peerBody, string) {
	path := "/node/v1/blobs/" + kind + "/" + id
	octx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := n.serverDo(octx, "GET", path+"/peers", nil, nil)
	if err != nil {
		return nil, "" // an older server (404), or the download reports it
	}
	var offer proto.PeerOffer
	err = json.NewDecoder(resp.Body).Decode(&offer)
	resp.Body.Close()
	if err != nil || offer.SHA256 == "" || offer.Size <= peerHead {
		return nil, ""
	}
	for _, p := range offer.Peers {
		n.mu.Lock()
		down := time.Now().Before(n.peerDown[p.NodeID])
		n.mu.Unlock()
		if down {
			continue
		}
		rc, err := openPeer(ctx, p, offer.Size)
		if err != nil {
			n.log.Info("a node on this network has the file but did not send it; taking it from elsewhere", "id", id, "peer", p.NodeID, "err", err)
			if errors.Is(err, errPeerUnreachable) {
				n.markPeerDown(p.NodeID)
			}
			continue
		}
		b := &peerBody{n: n, ctx: ctx, path: path, size: offer.Size, peerID: p.NodeID, peer: rc}
		hr, err := b.fromServer(0, peerHead)
		if err == nil {
			head := make([]byte, peerHead)
			_, err = io.ReadFull(hr, head)
			hr.Close()
			b.head = bytes.NewReader(head)
		}
		if err != nil {
			rc.Close()
			return nil, ""
		}
		b.winAt = time.Now()
		return b, offer.SHA256
	}
	return nil, ""
}

func (n *Node) markPeerDown(id string) {
	n.mu.Lock()
	n.peerDown[id] = time.Now().Add(peerDownFor)
	n.mu.Unlock()
}

var errPeerUnreachable = errors.New("cannot reach the peer")

// openPeer asks p for the blob from peerHead on.
func openPeer(ctx context.Context, p proto.Peer, size int64) (io.ReadCloser, error) {
	conn, err := dialPeer(ctx, p)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		DialTLSContext:        func(context.Context, string, string) (net.Conn, error) { return conn, nil },
		ResponseHeaderTimeout: 2 * time.Minute, // the holder may have to compact its copy first
		DisableKeepAlives:     true,
	}
	resp, err := doReq(ctx, &http.Client{Transport: tr}, "GET", "https://peer/", nil,
		http.Header{"Authorization": {"Bearer " + p.Token}, "Range": {fmt.Sprintf("bytes=%d-", int64(peerHead))}})
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusPartialContent || resp.ContentLength != size-peerHead {
		resp.Body.Close()
		return nil, fmt.Errorf("unexpected answer: HTTP %d, %d bytes", resp.StatusCode, resp.ContentLength)
	}
	conn.strict.Store(true)
	return resp.Body, nil
}

// dialPeer tries all addresses of p at once and returns the first connection
// that shows the pinned certificate: a private address may belong to another
// machine here, which must not see the token.
func dialPeer(ctx context.Context, p proto.Peer) (*stallConn, error) {
	ctx, cancel := context.WithTimeout(ctx, peerDialTimeout)
	defer cancel()
	d := tls.Dialer{Config: &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // checked against the pin instead
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || certPin(cs.PeerCertificates[0].Raw) != p.Pin {
				return errors.New("not the peer's certificate")
			}
			return nil
		},
	}}
	type result struct {
		c   net.Conn
		err error
	}
	res := make(chan result, len(p.Addrs))
	for _, a := range p.Addrs {
		go func() {
			c, err := d.DialContext(ctx, "tcp", a)
			res <- result{c, err}
		}()
	}
	err := errors.New("no address")
	for i := range p.Addrs {
		r := <-res
		if r.err != nil {
			err = r.err
			continue
		}
		go func(left int) { // close what still connects
			for range left {
				if r := <-res; r.c != nil {
					r.c.Close()
				}
			}
		}(len(p.Addrs) - i - 1)
		return &stallConn{Conn: r.c}, nil
	}
	return nil, fmt.Errorf("%w: %v", errPeerUnreachable, err)
}

// stallConn, once strict, fails a read during which nothing arrives for
// peerWindow.
type stallConn struct {
	net.Conn
	strict atomic.Bool
}

func (c *stallConn) Read(b []byte) (int, error) {
	if c.strict.Load() {
		c.SetReadDeadline(time.Now().Add(peerWindow))
	}
	return c.Conn.Read(b)
}

func (b *peerBody) fromServer(from, n int64) (io.ReadCloser, error) {
	resp, err := b.n.serverDo(b.ctx, "GET", b.path, nil, http.Header{"Range": {fmt.Sprintf("bytes=%d-%d", from, from+n-1)}})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusPartialContent || resp.ContentLength != n {
		resp.Body.Close()
		return nil, fmt.Errorf("server ignored a range request (HTTP %d)", resp.StatusCode)
	}
	return resp.Body, nil
}

func (b *peerBody) Read(p []byte) (int, error) {
	if b.off == b.size {
		return 0, io.EOF
	}
	if b.head.Len() > 0 {
		n, err := b.head.Read(p)
		b.off += int64(n)
		return n, err
	}
	if b.peer != nil {
		n, err := b.peer.Read(p)
		b.off += int64(n)
		b.fromPeer += int64(n)
		b.winBytes += int64(n)
		if since := time.Since(b.winAt); since >= peerWindow {
			if err == nil && b.winBytes < peerMinBytes {
				err = fmt.Errorf("only %d KiB in %s", b.winBytes>>10, since.Round(time.Second))
			}
			b.winAt, b.winBytes = time.Now(), 0
		}
		if err != nil && b.off < b.size {
			b.peer.Close()
			b.peer = nil
			if b.ctx.Err() == nil {
				b.n.markPeerDown(b.peerID)
				b.n.log.Warn("a peer stopped sending; the rest comes from the server", "peer", b.peerID, "path", b.path, "at", b.off, "of", b.size, "err", err)
			}
		}
		return n, nil
	}
	if b.server == nil {
		var err error
		if b.server, err = b.fromServer(b.off, b.size-b.off); err != nil {
			return 0, err
		}
	}
	n, err := b.server.Read(p)
	b.off += int64(n)
	if err == io.EOF && b.off < b.size {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (b *peerBody) Close() error {
	for _, c := range []io.Closer{b.peer, b.server} {
		if c != nil {
			c.Close()
		}
	}
	return nil
}
