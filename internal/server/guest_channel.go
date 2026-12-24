package server

// Secure layer, guest channel (docs/design/secure-layer.md §5.2–5.3).
//
// The node used to receive a sandbox's whole guest config (env, secret files,
// SSH and registry logins, AI tokens) and the bearer token of the guest API,
// write them to the config drive and proxy every API call. A node owner could
// read all of it, or run commands in the sandbox, with `cat` and `curl`.
//
// Now the node gets a boot stub: the sandbox id, a one-time ticket, the
// server's URL and the SHA-256 pin of the server's channel key, and an ops
// token for the few calls it needs (health, prepare-stop, sync, freeze, thaw).
// The guest dials GET /guest/v1/connect (Upgrade: crowdvm-guest), runs TLS
// pinned to that key inside the upgraded connection, redeems the ticket and
// gets its config. The connection then carries a yamux session over which the
// server reaches the whole guest API; the node relays ciphertext.
//
// A node that rewrites the pin and runs a man in the middle, or boots a
// modified guest, still gets in: without confidential-computing hardware the
// host controls the VM. A ticket redeemed twice is reported to the sandbox
// owner.

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/mux"
	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/store"
	"github.com/hashicorp/yamux"
)

func init() {
	store.Register("guest_channel", store.Migration{Version: 1, SQL: `
CREATE TABLE guest_channels (
  sandbox_id TEXT PRIMARY KEY,
  node_id TEXT NOT NULL,
  ticket_hash TEXT NOT NULL,
  session_hash TEXT NOT NULL DEFAULT '',
  config TEXT NOT NULL,
  issued_at INTEGER NOT NULL,
  redeemed_at INTEGER
);`}, store.Migration{Version: 2, SQL: `
ALTER TABLE guest_channels ADD COLUMN data_key TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN data_key TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN disk TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN data_key TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN disk TEXT NOT NULL DEFAULT '';`}, store.Migration{Version: 3, SQL: `
ALTER TABLE guest_channels ADD COLUMN hello_hash TEXT NOT NULL DEFAULT '';`}, store.Migration{Version: 4, SQL: `
ALTER TABLE guest_channels ADD COLUMN rekey_from TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN rekey_from TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN rekey_from TEXT NOT NULL DEFAULT '';`})
}

// Encrypted data partition (secure-layer.md §5.4, one-disk variant). Image v4
// guests keep every write on a LUKS2 partition of the sandbox disk, opened
// before systemd starts with a key that only the server holds. The key
// follows the disk content: a snapshot records the key of the sandbox it
// came from (sandboxes.data_key and disk are copied into the row), and a
// boot from a snapshot takes that key; a boot from the base image gets a new
// one. Keys are sealed like env secrets.
//
// A copy (a deploy of a saved or shared snapshot, or a fork) shares its
// source's key unless it was made with newDiskKey (bugs-r14-opus 1): then
// its first boot gets a new key, and the source's key stays pending in
// rekey_from. Every ticket redemption sends both until the guest has
// re-encrypted its volume to the new key and confirmed (POST /v1/rekeyed).

// ensureDiskKey sets the sandbox's disk key for a boot from parent ("" =
// the base image) and returns it sealed.
func (s *Server) ensureDiskKey(sbID, parent string) (string, error) {
	var sealed, old, owner string
	if parent != "" {
		_ = s.DB.QueryRow(`SELECT data_key,rekey_from,COALESCE(sandbox_id,'') FROM snapshots WHERE id=?`, parent).Scan(&sealed, &old, &owner)
		if sealed == "" { // recorded without one (a rollback): the sandbox that made it
			_ = s.DB.QueryRow(`SELECT COALESCE(data_key,'') FROM sandboxes WHERE id=(SELECT sandbox_id FROM snapshots WHERE id=?)`, parent).Scan(&sealed)
		}
		if sealed == "" { // a snapshot from before disk keys: the sandbox's own
			_ = s.DB.QueryRow(`SELECT data_key FROM sandboxes WHERE id=?`, sbID).Scan(&sealed)
		}
	}
	var cur, pending string
	var newKey bool
	_ = s.DB.QueryRow(`SELECT data_key,rekey_from,COALESCE(json_extract(extra,'$.newDiskKey'),0) FROM sandboxes WHERE id=?`, sbID).Scan(&cur, &pending, &newKey)
	switch {
	case sealed != "" && pending != "" && (sealed == cur || sealed == pending):
		// A re-encryption to cur is not confirmed yet; this disk opens
		// with one of the two.
		return cur, nil
	case sealed != "" && newKey && old == "" && owner != sbID && s.encryptedChain(parent):
		// A copy that asked for its own key, booting from its source's
		// disk (bugs-r14-opus 1).
		old, sealed = sealed, ""
	}
	if sealed == "" {
		k := make([]byte, 64)
		if _, err := rand.Read(k); err != nil {
			return "", err
		}
		var err error
		if sealed, err = s.sealSecret(base64.StdEncoding.EncodeToString(k)); err != nil {
			return "", err
		}
	}
	_, err := s.DB.Exec(`UPDATE sandboxes SET data_key=?, rekey_from=? WHERE id=?`, sealed, old, sbID)
	return sealed, err
}

// errRekeyPending: no copy of a disk that is still getting its own key. Its
// snapshot may open with either key, and a copy would carry the source's old
// key along (bugs-r18-sonnet 1).
var errRekeyPending = ErrD(409, "disk_rekey_pending", "This sandbox is still re-encrypting its disk to a key of its own (its first start after being copied with --new-key). Retry in a few minutes.",
	map[string]any{"retryable": true, "retryAfterSeconds": 60})

// errRekeyMidSnapshot: a snapshot taken while its sandbox re-encrypted its
// disk keeps that mark for good: which key opens it is not known, so it is
// not copied, also after its sandbox finished (bugs-r19-sonnet 1).
var errRekeyMidSnapshot = ErrD(409, "snapshot_taken_during_rekey", "This snapshot was taken while its sandbox was re-encrypting its disk to a key of its own, so it cannot be copied. Save a new snapshot of the sandbox (or fork the running sandbox) instead.",
	map[string]any{"retryable": false})

// copyRekeyErr: why snapshot id cannot be copied now (nil: it can).
func (s *Server) copyRekeyErr(id string) error {
	if !s.snapshotRekeyPending(id) {
		return nil
	}
	var sbID string
	_ = s.DB.QueryRow(`SELECT COALESCE(sandbox_id,'') FROM snapshots WHERE id=?`, id).Scan(&sbID)
	if s.sandboxRekeyPending(sbID) {
		return errRekeyPending // its sandbox is still at it: retry
	}
	return errRekeyMidSnapshot
}

func (s *Server) sandboxRekeyPending(id string) bool {
	var p string
	_ = s.DB.QueryRow(`SELECT rekey_from FROM sandboxes WHERE id=?`, id).Scan(&p)
	return p != ""
}

func (s *Server) snapshotRekeyPending(id string) bool {
	if id == "" {
		return false
	}
	var p string
	_ = s.DB.QueryRow(`SELECT rekey_from FROM snapshots WHERE id=?`, id).Scan(&p)
	return p != ""
}

// diskRekeyed: the guest re-encrypted its data partition to the key whose
// SHA-256 is keyHash (hex); its old key is no longer needed. A repeated
// confirmation (its answer was lost) succeeds again.
func (s *Server) diskRekeyed(sbID, keyHash string) bool {
	var sealed string
	if s.DB.QueryRow(`SELECT data_key FROM sandboxes WHERE id=?`, sbID).Scan(&sealed) != nil || sealed == "" {
		return false
	}
	plain, err := s.openSecret(sealed)
	if err != nil {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(plain)
	if h := sha256.Sum256(raw); err != nil || hex.EncodeToString(h[:]) != keyHash {
		return false // a key of an earlier boot
	}
	if res, err := s.DB.Exec(`UPDATE sandboxes SET rekey_from='' WHERE id=? AND data_key=? AND rekey_from != ''`, sbID, sealed); err != nil {
		return false
	} else if n, _ := res.RowsAffected(); n > 0 {
		s.Log.Info("encrypted disk re-keyed to its own key; the old key is dropped", "sandbox", sbID)
	}
	_, _ = s.DB.Exec(`UPDATE guest_channels SET rekey_from='' WHERE sandbox_id=?`, sbID)
	return true
}

// encryptedChain: the snapshot holds an encrypted data partition; only nodes
// with the guest channel can boot it (the key comes over the channel).
func (s *Server) encryptedChain(snapID string) bool {
	var disk string
	_ = s.DB.QueryRow(`SELECT disk FROM snapshots WHERE id=?`, snapID).Scan(&disk)
	return disk == "luks"
}

// GuestUpgradeProto is the Upgrade token of GET /guest/v1/connect.
const GuestUpgradeProto = "crowdvm-guest"

// guestTicketTTL: how long a boot ticket may wait for its first redemption
// (boots wait for image and snapshot downloads first).
var guestTicketTTL = 2 * time.Hour

// GuestConn is a connected guest channel.
type GuestConn struct {
	SandboxID, NodeID string
	sess              *yamux.Session
	transport         *http.Transport
	connectedAt       time.Time
	heard             atomic.Int64 // last answer to a ping, Unix ms
	conn              net.Conn
}

const guestPing = 5 * time.Second

// listen notes when the guest answers, until the channel ends.
func (g *GuestConn) listen() {
	for {
		if _, err := g.sess.Ping(); err == nil {
			g.heard.Store(time.Now().UnixMilli())
		} else if g.closed() {
			return // a ping that timed out is no end: the session may live on
		}
		time.Sleep(guestPing)
	}
}

// resetSilent ends the guest channels of a node that is back but whose channels
// stay silent: TCP doubles its pauses, so after 60 s without a link it can stay
// silent for a minute more (mux.Patient: where it does not). The guest gets the
// reset and connects again at once. After less than that TCP gets its time, or
// the calls that are under way would be lost.
func (s *Server) resetSilent(ctx context.Context, nodeID string, wait time.Duration) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(wait):
	}
	for _, g := range s.guests.on(nodeID) {
		if time.Since(time.UnixMilli(g.heard.Load())) < time.Minute {
			continue
		}
		s.Log.Info("guest channel silent although its node is back: reset", "sandbox", g.SandboxID)
		c := g.conn
		if t, ok := c.(*tls.Conn); ok {
			c = t.NetConn()
		}
		if t, ok := c.(*net.TCPConn); ok {
			_ = t.SetLinger(0) // a reset; a normal end would wait behind the lost data
		}
		_ = c.Close()
	}
}

// ready waits while the channel is silent; false: it ended.
func (g *GuestConn) ready(ctx context.Context) bool {
	if time.Since(time.UnixMilli(g.heard.Load())) < 2*guestPing {
		return true
	}
	answer := make(chan error, 1)
	go func() { _, err := g.sess.Ping(); answer <- err }()
	select {
	case err := <-answer:
		return err == nil
	case <-ctx.Done():
		return false
	}
}

func (g *GuestConn) closed() bool { return g.sess.IsClosed() }

type guestRegistry struct {
	mu      sync.Mutex
	m       map[string]*GuestConn
	reboots map[string][]time.Time // re-tickets per sandbox, last 10 minutes
	expect  map[string]time.Time   // announced reboots and server-side recovers
}

// expectReboot: the guest announced a reboot, or the server power-cycles it.
func (r *guestRegistry) expectReboot(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.expect == nil {
		r.expect = map[string]time.Time{}
	}
	r.expect[id] = time.Now()
}

// forgetExpected drops an announcement: a new boot was issued, and an
// announcement belongs to the boot that made it (bugs-r14-sonnet 1).
func (r *guestRegistry) forgetExpected(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.expect, id)
}

// takeExpected reports (and forgets) a reboot expected in the last 3 minutes.
func (r *guestRegistry) takeExpected(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.expect[id]
	delete(r.expect, id)
	return ok && time.Since(t) < 3*time.Minute
}

// rebooted records a re-ticket and returns how many happened in the last
// 10 minutes.
func (r *guestRegistry) rebooted(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reboots == nil {
		r.reboots = map[string][]time.Time{}
	}
	var keep []time.Time
	for _, t := range r.reboots[id] {
		if time.Since(t) < 10*time.Minute {
			keep = append(keep, t)
		}
	}
	r.reboots[id] = append(keep, time.Now())
	return len(r.reboots[id])
}

func (r *guestRegistry) get(id string) *GuestConn {
	r.mu.Lock()
	defer r.mu.Unlock()
	if g := r.m[id]; g != nil && !g.closed() {
		return g
	}
	return nil
}

func (r *guestRegistry) set(g *GuestConn) *GuestConn {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[string]*GuestConn{}
	}
	old := r.m[g.SandboxID]
	r.m[g.SandboxID] = g
	return old
}

// on returns the channels of the sandboxes on a node.
func (r *guestRegistry) on(nodeID string) (out []*GuestConn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, g := range r.m {
		if g.NodeID == nodeID {
			out = append(out, g)
		}
	}
	return out
}

func (r *guestRegistry) remove(g *GuestConn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m[g.SandboxID] == g {
		delete(r.m, g.SandboxID)
	}
}

// guestKey is the server's guest-channel key and self-signed certificate
// (guest-tls.pem in the data dir, made once). Its SPKI hash is the pin.
type guestKey struct {
	once sync.Once
	cert tls.Certificate
	pin  string
	err  error
}

func (s *Server) guestCert() (tls.Certificate, string, error) {
	s.gkey.once.Do(func() {
		path := filepath.Join(s.Cfg.DataDir, "guest-tls.pem")
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			b, err = newGuestCertPEM()
			if err == nil {
				err = os.WriteFile(path, b, 0o600)
			}
		}
		if err != nil {
			s.gkey.err = err
			return
		}
		cert, err := tls.X509KeyPair(b, b)
		if err != nil {
			s.gkey.err = fmt.Errorf("%s: %v", path, err)
			return
		}
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			s.gkey.err = err
			return
		}
		cert.Leaf = leaf
		s.gkey.cert, s.gkey.pin = cert, SPKIPin(leaf)
	})
	return s.gkey.cert, s.gkey.pin, s.gkey.err
}

// SPKIPin is base64(SHA-256(SubjectPublicKeyInfo)) of a certificate.
func SPKIPin(c *x509.Certificate) string {
	h := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return base64.StdEncoding.EncodeToString(h[:])
}

func newGuestCertPEM() ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "crowdvm guest channel"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(30, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"crowdvm-guest-channel"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	out := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	return append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...), nil
}

// channelNode reports whether boots on node n use the guest channel.
func (s *Server) channelNode(n *Node) bool {
	return !s.Cfg.NoGuestChannel && n != nil && n.Info.GuestChannel
}

// issueGuestChannel stores the full guest config for this boot (sealed) and
// returns the stub the node gets in its place. A new boot replaces the row:
// the previous boot's ticket and session stop working.
func (s *Server) issueGuestChannel(sb *Sandbox, nodeID string, full proto.GuestConfig) (proto.GuestConfig, error) {
	_, pin, err := s.guestCert()
	if err != nil {
		return proto.GuestConfig{}, err
	}
	ops := full.Token // the node's ops token; the guest API itself is channel-only
	full.Token, full.Channel = "", nil
	b, err := json.Marshal(full)
	if err != nil {
		return proto.GuestConfig{}, err
	}
	sealed, err := s.sealSecret(string(b))
	if err != nil {
		return proto.GuestConfig{}, err
	}
	ticket := randToken(40)
	var key, oldKey string
	_ = s.DB.QueryRow(`SELECT data_key,rekey_from FROM sandboxes WHERE id=?`, sb.ID).Scan(&key, &oldKey)
	s.guests.forgetExpected(sb.ID) // bugs-r14-sonnet 1
	if _, err := s.DB.Exec(`INSERT INTO guest_channels(sandbox_id,node_id,ticket_hash,session_hash,config,issued_at,redeemed_at,data_key,hello_hash,rekey_from) VALUES(?,?,?,'',?,?,NULL,?,'',?)
ON CONFLICT(sandbox_id) DO UPDATE SET node_id=excluded.node_id, ticket_hash=excluded.ticket_hash, session_hash='', config=excluded.config, issued_at=excluded.issued_at, redeemed_at=NULL, data_key=excluded.data_key, hello_hash='', rekey_from=excluded.rekey_from`,
		sb.ID, nodeID, hashToken(ticket), sealed, store.Now(), key, oldKey); err != nil {
		return proto.GuestConfig{}, err
	}
	if old := s.guests.get(sb.ID); old != nil { // the previous boot's channel
		_ = old.sess.Close()
	}
	return proto.GuestConfig{
		SandboxID: full.SandboxID, Token: ops, ListenAddr: full.ListenAddr, Hostname: full.Hostname,
		Boot: full.Boot, FirstBoot: full.FirstBoot, Desktop: full.Desktop,
		Channel: &proto.GuestChannel{URL: s.envGuestURL(), Pin: pin, Ticket: ticket},
	}, nil
}

// channelMode: the sandbox's current boot uses the guest channel (its API is
// reachable only through it).
func (s *Server) channelMode(sb *Sandbox) bool {
	var node string
	if s.DB.QueryRow(`SELECT node_id FROM guest_channels WHERE sandbox_id=?`, sb.ID).Scan(&node) != nil {
		return false
	}
	return node == sb.NodeID
}

func (s *Server) dropGuestChannel(id string) {
	_, _ = s.DB.Exec(`DELETE FROM guest_channels WHERE sandbox_id=?`, id)
	if g := s.guests.get(id); g != nil {
		_ = g.sess.Close()
	}
}

// handleGuestReboot: POST /node/v1/sandboxes/{id}/reboot. A channel guest
// keeps its session in RAM only (a session on the disk would let the node
// read it and fetch the config), so after a reboot it needs a new one-time
// ticket. Its node asks for one once the old boot's channel has closed; while
// the guest is connected the answer is 409 and the node retries. Only a
// reboot the guest announced on its channel before going down (or a recover
// the server started) gets a ticket: a node that kills its VM to get one of
// its own gets 403, and the sandbox waits for its owner.
func (s *Server) handleGuestReboot(w http.ResponseWriter, r *http.Request) {
	n := nodeFrom(r)
	sb, err := s.SandboxByID(r.PathValue("id"))
	var node, sealed string
	if err == nil {
		err = s.DB.QueryRow(`SELECT node_id,config FROM guest_channels WHERE sandbox_id=?`, sb.ID).Scan(&node, &sealed)
	}
	if err != nil || n == nil || sb.DeletedAt != nil || sb.NodeID != n.ID || node != n.ID {
		http.Error(w, "no channel sandbox of this node", 404)
		return
	}
	if s.guests.get(sb.ID) != nil {
		http.Error(w, "guest_connected", 409)
		return
	}
	if !sb.Usable() && sb.State != api.StateError && sb.State != api.StateProvisioned {
		// Only a sandbox with a machine on this node reboots (running, or in
		// error for a recover: bugs-r15-sonnet 1): a stopped one (its guest
		// announced the shutdown) or one starting elsewhere gets no ticket
		// (bugs-r14-sonnet 1).
		http.Error(w, "not_running: the sandbox is not running", 404) // not 409: the node gives up
		return
	}
	if !s.guests.takeExpected(sb.ID) {
		// The machine went down without shutting down: a crash, a kernel
		// panic, or its node killed it to get a ticket of its own. No
		// ticket: the sandbox stops until its owner recovers it.
		s.Log.Warn("guest channel: unannounced reboot, no new ticket", "sandbox", sb.ID, "node", n.ID)
		s.notifySandbox(sb, "security_unannounced_reboot", "warning", time.Minute, "Stopped after an unexpected restart",
			sb.Name+" went down without shutting down, so it was not started again: a crash or kernel panic does this, and so does a node that tries to read the sandbox's configuration and disk key. Run `crowdvm recover "+sb.ID+"` to start it again with its disk as it was (`crowdvm resume` would start from the last snapshot).")
		http.Error(w, "unannounced_reboot: the machine went down without shutting down; `crowdvm recover` starts it again", 403)
		return
	}
	plain, err := s.openSecret(sealed)
	var cfg proto.GuestConfig
	if err == nil {
		err = json.Unmarshal([]byte(plain), &cfg)
	}
	if err != nil {
		http.Error(w, "config_unreadable", 500)
		return
	}
	// The disk is the one that was running: nothing one-time runs again.
	cfg.Boot, cfg.FirstBoot, cfg.Scrub, cfg.Files, cfg.SetupScript = proto.BootRecover, false, nil, nil, ""
	stub, err := s.issueGuestChannel(sb, n.ID, cfg)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	count := s.guests.rebooted(sb.ID)
	s.Log.Info("guest channel: new ticket for a reboot", "sandbox", sb.ID, "node", n.ID, "last10min", count)
	if count > 3 {
		s.notifySandbox(sb, "security_reboots", "warning", time.Hour, "Frequent reboots",
			fmt.Sprintf("%s rebooted %d times in 10 minutes. Each reboot gives its node a new one-time boot ticket; if nobody in the sandbox rebooted it, the node may be trying to read the sandbox's configuration.", sb.Name, count))
	}
	writeRawJSON(w, 200, stub.Channel)
}

var errGuestChannelDown = errors.New("the sandbox's guest channel is not connected (the machine is starting, rebooting or lost its network)")

// redeemGuest checks a hello and returns the session to use from now on, the
// guest config and, on a ticket redemption, the disk key (and the key it
// replaces while a re-encryption is pending).
func (s *Server) redeemGuest(h proto.GuestHello) (string, *proto.GuestConfig, *Sandbox, [2]string, error) {
	fail := func(code string) (string, *proto.GuestConfig, *Sandbox, [2]string, error) {
		return "", nil, nil, [2]string{}, errors.New(code)
	}
	var nodeID, ticketHash, sessionHash, sealed, sealedKey, sealedOld, helloHash string
	var issued int64
	var redeemed sql.NullInt64
	err := s.DB.QueryRow(`SELECT node_id,ticket_hash,session_hash,config,issued_at,redeemed_at,data_key,hello_hash,rekey_from FROM guest_channels WHERE sandbox_id=?`, h.SandboxID).
		Scan(&nodeID, &ticketHash, &sessionHash, &sealed, &issued, &redeemed, &sealedKey, &helloHash, &sealedOld)
	if err != nil {
		return fail("unknown_sandbox")
	}
	sb, err := s.SandboxByID(h.SandboxID)
	if err != nil || sb.DeletedAt != nil {
		return fail("unknown_sandbox")
	}
	if sb.NodeID != nodeID {
		return fail("not_placed_here")
	}
	session, key, oldKey := h.Session, "", ""
	switch {
	case h.Ticket != "":
		if hashToken(h.Ticket) != ticketHash {
			return fail("ticket_invalid")
		}
		// The same guest retrying after its welcome was lost: its nonce
		// travels inside TLS, so the node that relays (and can cut) the
		// connection cannot know it. A new session replaces the first
		// (bugs-r14-sonnet 3).
		retry := redeemed.Valid && h.Nonce != "" && helloHash != "" && hashToken(h.Nonce) == helloHash &&
			store.Now()-issued <= guestTicketTTL.Milliseconds()
		if retry {
			session = randToken(40)
			if _, err := s.DB.Exec(`UPDATE guest_channels SET session_hash=? WHERE sandbox_id=? AND ticket_hash=? AND hello_hash=?`,
				hashToken(session), sb.ID, ticketHash, helloHash); err != nil {
				return fail("retry_later") // a database error: the guest tries again (bugs-r15-sonnet)
			}
			key, oldKey = sealedKey, sealedOld
			break
		}
		if redeemed.Valid {
			s.Log.Warn("guest channel: boot ticket redeemed twice", "sandbox", sb.ID, "node", nodeID)
			s.notifySandbox(sb, "security_ticket_reused", "warning", time.Hour, "Possible tampering on a node",
				"Someone presented the one-time boot ticket of "+sb.Name+" a second time. Only the sandbox's own machine should hold it, so the node that hosts it may be trying to read the sandbox's configuration. The second attempt was refused.")
			return fail("ticket_used")
		}
		if store.Now()-issued > guestTicketTTL.Milliseconds() {
			return fail("ticket_expired")
		}
		session = randToken(40)
		nonceHash := ""
		if h.Nonce != "" {
			nonceHash = hashToken(h.Nonce)
		}
		res, err := s.DB.Exec(`UPDATE guest_channels SET session_hash=?, redeemed_at=?, hello_hash=? WHERE sandbox_id=? AND ticket_hash=? AND redeemed_at IS NULL`,
			hashToken(session), store.Now(), nonceHash, sb.ID, ticketHash)
		if err != nil {
			return fail("retry_later") // a database error: the guest tries again (bugs-r15-sonnet)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fail("ticket_used")
		}
		if h.Disk == "luks" || h.Disk == "plain" {
			_, _ = s.DB.Exec(`UPDATE sandboxes SET disk=? WHERE id=?`, h.Disk, sb.ID)
		}
		key, oldKey = sealedKey, sealedOld
	case h.Session != "" && sessionHash != "" && hashToken(h.Session) == sessionHash:
	default:
		return fail("session_invalid")
	}
	plain, err := s.openSecret(sealed)
	if err != nil {
		return fail("config_unreadable")
	}
	var cfg proto.GuestConfig
	if err := json.Unmarshal([]byte(plain), &cfg); err != nil {
		return fail("config_unreadable")
	}
	var keys [2]string
	for i, k := range []string{key, oldKey} {
		if k != "" {
			if keys[i], err = s.openSecret(k); err != nil {
				return fail("config_unreadable")
			}
		}
	}
	return session, &cfg, sb, keys, nil
}

// handleGuestConnect: GET /guest/v1/connect (Upgrade: crowdvm-guest), from a
// guest through its node's network. Authentication happens inside TLS.
func (s *Server) handleGuestConnect(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), GuestUpgradeProto) {
		api.WriteError(w, Err(400, "upgrade_required", "Upgrade: "+GuestUpgradeProto+" required."))
		return
	}
	cert, _, err := s.guestCert()
	if err != nil {
		api.WriteError(w, Err(503, "guest_channel_unavailable", err.Error()))
		return
	}
	conn, rw, err := mux.HijackUpgrade(w)
	if err != nil {
		return
	}
	tc := tls.Server(&readerConn{Conn: conn, r: rw.Reader}, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
	_ = tc.SetDeadline(time.Now().Add(30 * time.Second))
	br := bufio.NewReader(tc)
	line, err := br.ReadSlice('\n')
	if err != nil {
		tc.Close()
		return
	}
	var h proto.GuestHello
	welcome := proto.GuestWelcome{}
	var sb *Sandbox
	var keys [2]string
	if json.Unmarshal(line, &h) != nil || h.SandboxID == "" {
		welcome.Error = "bad_hello"
	} else if welcome.Session, welcome.Config, sb, keys, err = s.redeemGuest(h); err != nil {
		welcome.Error = err.Error()
	}
	welcome.DataKey, welcome.OldDataKey = keys[0], keys[1]
	out, _ := json.Marshal(welcome)
	_, werr := tc.Write(append(out, '\n'))
	if welcome.Error != "" || werr != nil {
		s.Log.Info("guest channel refused", "sandbox", h.SandboxID, "err", welcome.Error, "from", s.clientIP(r))
		tc.Close()
		return
	}
	_ = tc.SetDeadline(time.Time{})
	sess, err := yamux.Server(mux.OneWrite(&readerConn{Conn: tc, r: br}), mux.GuestConfig())
	if err != nil {
		tc.Close()
		return
	}
	g := &GuestConn{SandboxID: sb.ID, NodeID: sb.NodeID, sess: sess, transport: mux.Transport(sess), connectedAt: time.Now(), conn: conn}
	g.heard.Store(time.Now().UnixMilli())
	go g.listen()
	old := s.guests.set(g)
	var cur string
	if s.DB.QueryRow(`SELECT session_hash FROM guest_channels WHERE sandbox_id=?`, sb.ID).Scan(&cur) != nil || cur != hashToken(welcome.Session) {
		// A new boot was issued while this (old) session connected: it
		// must not take the new boot's place.
		s.guests.remove(g)
		_ = sess.Close()
		return
	}
	if old != nil && !old.closed() {
		// The machine rebooted or its network blipped; or someone holding
		// the session took over. The newest connection wins.
		s.Log.Info("guest channel replaced", "sandbox", sb.ID)
		_ = old.sess.Close()
	}
	s.Log.Info("guest channel connected", "sandbox", sb.ID, "node", sb.NodeID)
	go func() {
		_ = mux.ServeLimit(sess, s.guestStreams(g, welcome.Config.Egress == "server"), maxGuestStreams)
	}()
	s.Go(func(ctx context.Context) { s.followGuestChannelEvents(ctx, g) })
	s.Go(func(ctx context.Context) { s.pushGuestFirewall(ctx, g) })
	select {
	case <-sess.CloseChan():
	case <-s.ctx.Done():
		_ = sess.Close()
	}
	s.guests.remove(g)
	s.Log.Info("guest channel closed", "sandbox", sb.ID)
}

// guestLastEvent: the newest guest event time seen per sandbox, so a channel
// reconnect replays only what was missed.
var guestLastEvent sync.Map // sandbox id -> time.Time

// followGuestChannelEvents does over the channel what the node does for
// legacy guests: follow /v1/internal/events/stream and handle each event.
func (s *Server) followGuestChannelEvents(ctx context.Context, g *GuestConn) {
	// The stream ends with the channel, or early (a guest error, an agent
	// restart that kept the channel): follow again while it is up.
	for backoff := time.Second; !g.closed() && ctx.Err() == nil; backoff = min(backoff*2, 30*time.Second) {
		start := time.Now()
		s.followGuestEventsOnce(ctx, g)
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-g.sess.CloseChan():
			return
		case <-time.After(backoff):
		}
	}
}

func (s *Server) followGuestEventsOnce(ctx context.Context, g *GuestConn) {
	since := time.Unix(1, 0)
	if v, ok := guestLastEvent.Load(g.SandboxID); ok {
		since = v.(time.Time)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-g.sess.CloseChan():
			cancel()
		case <-ctx.Done():
		}
	}()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://guest/v1/internal/events/stream?since="+url.QueryEscape(since.UTC().Format(time.RFC3339Nano)), nil)
	if err != nil {
		return
	}
	resp, err := (&http.Client{Transport: g.transport}).Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var ge proto.GuestEvent
		if json.Unmarshal(line, &ge) != nil {
			continue
		}
		if ge.Time.IsZero() {
			ge.Time = time.Now().UTC()
		}
		if v, ok := guestLastEvent.Load(g.SandboxID); !ok || ge.Time.After(v.(time.Time)) {
			guestLastEvent.Store(g.SandboxID, ge.Time)
		}
		s.onGuestEvent(g.NodeID, g.SandboxID, ge)
	}
}

// pushGuestFirewall opens the sandbox's direct TCP ports in the guest
// firewall (the node does this for legacy guests; it may not for channel
// guests, or it could open any port of the guest to itself).
func (s *Server) pushGuestFirewall(ctx context.Context, g *GuestConn) {
	n, err := s.NodeByID(g.NodeID)
	if err != nil || n.Info.DirectHost == "" {
		return // no direct ports on this node: the guest firewall stays closed
	}
	open := []string{}
	for _, p := range s.directPortsOf(g.SandboxID) {
		if p.Proto == "" || p.Proto == "tcp" {
			open = append(open, fmt.Sprint(p.Port)+"/tcp")
		}
	}
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	b, _ := json.Marshal(map[string]any{"open": open})
	req, err := http.NewRequestWithContext(cctx, "PUT", "http://guest/v1/internal/firewall", strings.NewReader(string(b)))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if resp, err := (&http.Client{Transport: g.transport}).Do(req); err == nil {
		resp.Body.Close()
	}
}

// ---------------------------------------------------------------------------
// Routing: NodeConn calls for /v1/vms/{id}/guest/... and tunnels go over the
// guest channel when the sandbox uses one.
// ---------------------------------------------------------------------------

// guestRoute: for a channel sandbox, its connection (nil while it is down:
// errGuestChannelDown) and true; false for legacy sandboxes.
func (s *Server) guestRoute(sandboxID string) (*GuestConn, bool) {
	if g := s.guests.get(sandboxID); g != nil {
		return g, true
	}
	sb, err := s.SandboxByID(sandboxID)
	if err != nil || !s.channelMode(sb) {
		return nil, false
	}
	return nil, true
}

// routedTransport sends guest API requests of channel sandboxes over their
// channel and everything else to the node.
type routedTransport struct {
	since time.Time // the node connected
	node  http.RoundTripper
	route func(sandboxID string) (*GuestConn, bool)
}

func (t *routedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if id, rest, ok := guestPathOf(r.URL.Path); ok && t.route != nil {
		if g, channel := t.route(id); channel {
			if g = t.ready(r.Context(), id, g); g == nil {
				if r.Body != nil {
					r.Body.Close()
				}
				return nil, errGuestChannelDown
			}
			out := r.Clone(r.Context())
			out.URL.Path, out.URL.RawPath = "/v1/"+rest, ""
			out.URL.Host, out.Host = "guest", "guest"
			return g.transport.RoundTrip(out)
		}
	}
	return t.node.RoundTrip(r)
}

// ready returns the channel of a sandbox once its link is not silent. A call
// sent into a silent channel can be lost with it, and nobody knows whether it
// ran. This way it goes out once, on the next channel if need be.
func (t *routedTransport) ready(ctx context.Context, id string, g *GuestConn) *GuestConn {
	wait := 15*time.Second - time.Since(t.since) // its node can be back before it
	if g != nil {
		wait = mux.GapMax
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for channel := true; channel; g, channel = t.route(id) { // the guest dials again
		if g != nil && !g.closed() && g.ready(ctx) {
			return g
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil
}

// guestPathOf splits /v1/vms/{id}/guest/{rest}.
func guestPathOf(p string) (id, rest string, ok bool) {
	tail, ok := strings.CutPrefix(p, "/v1/vms/")
	if !ok {
		return "", "", false
	}
	id, rest, ok = strings.Cut(tail, "/guest/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return "", "", false
	}
	return id, rest, true
}

// dialGuestTunnel opens /v1/tunnel?port=N over a channel.
func dialGuestTunnel(g *GuestConn, port int) (net.Conn, error) {
	st, err := g.sess.Open()
	if err != nil {
		return nil, err
	}
	return mux.DialUpgrade(st, "guest", fmt.Sprintf("/v1/tunnel?port=%d", port), nil)
}
