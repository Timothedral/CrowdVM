// Package mux carries HTTP in both directions over one yamux session that runs
// on a websocket (node dials server). It also has helpers for raw TCP tunnels
// via HTTP Upgrade.
package mux

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

// Config returns the yamux config used by both sides (large windows for
// snapshot transfer throughput on LAN).
func Config() *yamux.Config {
	c := yamux.DefaultConfig()
	c.MaxStreamWindowSize = 16 << 20
	c.KeepAliveInterval = 15 * time.Second
	c.ConnectionWriteTimeout = 30 * time.Second
	c.LogOutput = io.Discard
	return c
}

// GapMax is how long both sides keep a silent guest channel, with what runs on
// it: links here go silent for up to 90 s (a laptop sleeps) and come back.
const GapMax = 100 * time.Second

// GuestConfig is the server side of a guest channel: a 1 MiB window per
// stream, so an egress flow whose destination stops reading holds at most
// that much of the server's memory, not 16 MiB (bugs-r15-opus 3).
func GuestConfig() *yamux.Config {
	c := Config()
	c.MaxStreamWindowSize = 1 << 20
	c.ConnectionWriteTimeout, c.StreamOpenTimeout = GapMax, GapMax
	return c
}

// Accept upgrades an HTTP request to a websocket and returns the yamux server
// session (server side of the node connection).
func Accept(w http.ResponseWriter, r *http.Request) (*yamux.Session, error) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(-1)
	nc := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	return yamux.Server(OneWrite(nc), Config())
}

// dialHTTP is http.DefaultClient with Patient connections: the session decides
// when the link is gone. Windows gave up sooner, dozens of times a day on a
// powerline link.
var dialHTTP = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: Patient}).DialContext
	return &http.Client{Transport: t}
}()

// Dial dials the websocket URL (ws:// or wss://) with headers and returns the
// yamux client session (node side).
func Dial(ctx context.Context, url string, header http.Header) (*yamux.Session, error) {
	c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header, HTTPClient: dialHTTP})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols && resp.Body != nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024)) // all the library keeps
			return nil, &RefusedError{Status: resp.StatusCode, Body: b, err: err}
		}
		return nil, err
	}
	c.SetReadLimit(-1)
	nc := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	return yamux.Client(OneWrite(nc), Config())
}

// Listen listens on TCP for sessions: what it accepts is Patient
// and paced (Pace).
func Listen(ctx context.Context, addr string) (net.Listener, error) {
	lc := net.ListenConfig{Control: Patient}
	lc.SetMultipathTCP(false) // Go's default; Linux drops the options on accept
	l, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return pacedListener{l}, nil
}

// RefusedError: the server answered the upgrade with Status (e.g. 426 for
// a node too old for it) and Body (the first 1 KiB).
type RefusedError struct {
	Status int
	Body   []byte
	err    error
}

func (e *RefusedError) Error() string { return e.err.Error() }
func (e *RefusedError) Unwrap() error { return e.err }

// Ended is why s, which is over, ended.
func Ended(s *yamux.Session) error {
	_ = s.Close()
	for { // streams that nobody accepted may come first
		c, err := s.Accept()
		if err != nil {
			return err
		}
		_ = c.Close()
	}
}

// Serve serves h on every stream the peer opens, until the session closes.
func Serve(s *yamux.Session, h http.Handler) error { return ServeLimit(s, h, 0) }

// ServeLimit is Serve with at most max streams served at once (0: no cap);
// further streams wait in yamux's accept backlog, and past it are refused.
// A hostile peer cannot pile up streams and goroutines (bugs-r14-opus 3).
func ServeLimit(s *yamux.Session, h http.Handler, max int) error {
	var l net.Listener = streams{s}
	if max > 0 {
		l = &limitListener{Listener: l, sem: make(chan struct{}, max)}
	}
	// IdleTimeout: a peer that keeps idle streams open (a transport per
	// request) cannot pile them up for long (bugs-r14-opus 3).
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second}
	err := srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) || s.IsClosed() {
		return nil
	}
	return err
}

// streams accepts the streams of a session. http.Server takes ETIMEDOUT of the
// connection below for temporary and would ask the dead session for ever.
type streams struct{ *yamux.Session }

func (s streams) Accept() (net.Conn, error) {
	c, err := s.Session.Accept()
	if err != nil {
		return nil, fmt.Errorf("session: %w", err)
	}
	return c, nil
}

type limitListener struct {
	net.Listener
	sem chan struct{}
}

func (l *limitListener) Accept() (net.Conn, error) {
	l.sem <- struct{}{}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.sem
		return nil, err
	}
	return &limitConn{Conn: c, release: func() { <-l.sem }}, nil
}

type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

// Unwrap gives mux.Join the conn below, to abort it (bugs-r20-sonnet 4).
func (c *limitConn) Unwrap() net.Conn { return c.Conn }

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// CloseWrite keeps a stream's half-close (bugs-r14-sonnet 4).
func (c *limitConn) CloseWrite() error { return CloseWrite(c.Conn) }

// Client returns an http.Client whose connections are new streams on s.
// Use any host in URLs, e.g. "http://peer/v1/info".
func Client(s *yamux.Session) *http.Client {
	return &http.Client{Transport: Transport(s)}
}

// Transport sends each request on a stream of its own, which costs no round
// trip. On a reused one a gap in the link can hold a request up until the peer
// has closed the idle stream: EOF, and nobody may send a POST again.
func Transport(s *yamux.Session) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return s.Open()
		},
		DisableKeepAlives:     true,
		DisableCompression:    true,
		ExpectContinueTimeout: time.Second,
	}
}

// ---------------------------------------------------------------------------
// Upgrade tunnels
// ---------------------------------------------------------------------------

// UpgradeProto is the Upgrade token for raw TCP tunnels.
const UpgradeProto = "crowdvm-tunnel"

// HijackUpgrade answers an Upgrade request with 101 and returns the raw conn
// (server side of a tunnel endpoint).
func HijackUpgrade(w http.ResponseWriter) (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijack not supported")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + UpgradeProto + "\r\n\r\n")
	if err := rw.Flush(); err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, rw, nil
}

// DialUpgrade performs an Upgrade request for path over conn (already
// connected to the peer) and returns the tunnel conn on success.
func DialUpgrade(conn net.Conn, host, path string, header http.Header) (net.Conn, error) {
	req, _ := http.NewRequest("GET", "http://"+host+path, nil)
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", UpgradeProto)
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		conn.Close()
		return nil, fmt.Errorf("tunnel upgrade: %s: %s", resp.Status, b)
	}
	return &bufConn{Conn: conn, r: br}, nil
}

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

// Unwrap gives mux.Join the conn below, to abort it (bugs-r20-sonnet 4).
func (c *bufConn) Unwrap() net.Conn { return c.Conn }

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// CloseWrite half-closes, so Join still delivers the reply to a program that
// ended its request with shutdown(SHUT_WR) (bugs-r14-sonnet 4).
func (c *bufConn) CloseWrite() error { return CloseWrite(c.Conn) }

// CloseWrite half-closes c: a TCP or TLS conn with its CloseWrite, a yamux
// stream with Close (which only ends its write side).
func CloseWrite(c net.Conn) error {
	switch v := c.(type) {
	case interface{ CloseWrite() error }:
		return v.CloseWrite()
	case *yamux.Stream:
		return v.Close()
	}
	return errors.ErrUnsupported
}

// halfCloseIdle is how long the other direction may stay silent after one
// direction ended with a half-close. A full close looks the same as a
// half-close, so without it an abandoned session would live for ever. It is
// long enough for a backend that thinks before answering a half-closed
// request (tests shorten it).
var halfCloseIdle = func() *atomic.Int64 { var v atomic.Int64; v.Store(int64(time.Minute)); return &v }()

// Join copies in both directions and closes both ends once both are done. When
// one direction ends, the other end's write side is half-closed (if it can be),
// so the reply to a request that ended with a half-close still arrives, as long
// as the other direction keeps moving or answers within halfCloseIdle. An end
// without CloseWrite closes both at once.
func Join(a, b io.ReadWriteCloser) {
	var once sync.Once
	closeBoth := func() { once.Do(func() { a.Close(); b.Close() }) }
	var mu sync.Mutex
	var idle *time.Timer
	touch := func() { // data moved: push the idle deadline back
		mu.Lock()
		if idle != nil {
			idle.Reset(time.Duration(halfCloseIdle.Load()))
		}
		mu.Unlock()
	}
	copyDir := func(dst, src io.ReadWriteCloser) {
		tw := &touchWriter{Writer: dst, touch: touch}
		if _, err := io.Copy(tw, src); err != nil {
			// A failed read (the sender broke off: a truncated upload must
			// not look complete, bugs-r19-sonnet) or a write that timed out
			// (a stalled egress destination, bugs-r17-opus 1): abort both.
			// Another failed write keeps the half-close below, so an early
			// answer (a 413 to a large upload) still reaches the client
			// (bugs-r18-sonnet).
			ne, isNet := tw.err.(net.Error)
			if tw.err == nil || (isNet && ne.Timeout()) {
				if tw.err == nil {
					resetConn(dst) // a TCP receiver sees a reset, not a clean end
				}
				closeBoth()
				return
			}
		}
		if cw, ok := dst.(interface{ CloseWrite() error }); ok && cw.CloseWrite() == nil {
			mu.Lock()
			if idle == nil {
				idle = time.AfterFunc(time.Duration(halfCloseIdle.Load()), closeBoth)
			}
			mu.Unlock()
			return
		}
		closeBoth()
	}
	done := make(chan struct{})
	go func() { copyDir(a, b); close(done) }()
	copyDir(b, a)
	<-done
	mu.Lock()
	if idle != nil {
		idle.Stop()
	}
	mu.Unlock()
	closeBoth()
}

// touchWriter calls touch after every write.
type touchWriter struct {
	io.Writer
	touch func()
	err   error // the first write error
}

func (w *touchWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.touch()
	if err != nil && w.err == nil {
		w.err = err
	}
	return n, err
}

// resetConn makes the TCP conn below c (through wrappers that Unwrap) send
// a reset when it is closed. A yamux stream has no reset: it ends cleanly.
func resetConn(c any) {
	for i := 0; i < 8 && c != nil; i++ {
		if l, ok := c.(interface{ SetLinger(int) error }); ok {
			_ = l.SetLinger(0)
			return
		}
		u, ok := c.(interface{ Unwrap() net.Conn })
		if !ok {
			return
		}
		c = u.Unwrap()
	}
}
