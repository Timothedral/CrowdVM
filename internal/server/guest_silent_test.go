package server

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/mux"
	"github.com/hashicorp/yamux"
)

// A command must not go into a channel whose link is silent: if the channel
// ends, nobody knows whether it ran. It goes out once, on the next channel.
func TestNoCallGoesIntoASilentChannel(t *testing.T) {
	channel := func(peer func(net.Conn)) *GuestConn {
		a, b := net.Pipe()
		s, err := yamux.Server(a, mux.Config())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close(); b.Close() })
		go peer(b)
		return &GuestConn{SandboxID: "bx_1", sess: s, transport: mux.Transport(s)}
	}
	var lost bytes.Buffer
	read := make(chan struct{})
	silent := channel(func(c net.Conn) { io.Copy(&lost, c); close(read) })
	var ran atomic.Int32
	next := channel(func(c net.Conn) {
		s, _ := yamux.Client(c, mux.Config())
		mux.Serve(s, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { ran.Add(1); io.Copy(w, r.Body) }))
	})
	tr := &routedTransport{since: time.Now(), route: func(string) (*GuestConn, bool) {
		if silent.closed() {
			return next, true
		}
		return silent, true
	}}
	time.AfterFunc(300*time.Millisecond, func() { silent.sess.Close() })
	r, _ := http.NewRequest("POST", "http://node/v1/vms/bx_1/guest/commands", strings.NewReader("date"))
	resp, err := tr.RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "date" || ran.Load() != 1 {
		t.Errorf("answer %q, ran %d times", b, ran.Load())
	}
	// Nor does one fail because the channel comes back just after its node.
	var asked atomic.Int32
	tr.route = func(string) (*GuestConn, bool) {
		if asked.Add(1) < 3 {
			return nil, true
		}
		return next, true
	}
	r, _ = http.NewRequest("GET", "http://node/v1/vms/bx_1/guest/commands", nil)
	if resp, err := tr.RoundTrip(r); err != nil {
		t.Error(err)
	} else {
		resp.Body.Close()
	}
	<-read
	if bytes.Contains(lost.Bytes(), []byte("commands")) {
		t.Error("the call went into the silent channel too")
	}
}

// A node is back, and one channel of its sandboxes stays silent: only that one
// ends, and the other side hears of it although it cannot be written to.
func TestSilentChannelEndsWhenItsNodeIsBack(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	s := &Server{Log: slog.New(slog.DiscardHandler)}
	peers := map[string]net.Conn{}
	add := func(id, node string, silent time.Duration) {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		p, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.Close() })
		g := &GuestConn{SandboxID: id, NodeID: node, conn: p}
		g.heard.Store(time.Now().Add(-silent).UnixMilli())
		s.guests.set(g)
		peers[id] = c
	}
	add("silent", "back", 61*time.Second)
	add("alive", "back", 50*time.Second)
	add("away", "other", time.Minute)
	s.resetSilent(t.Context(), "back", time.Millisecond)
	for id, c := range peers {
		c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, err := c.Read(make([]byte, 1))
		if reset := errors.Is(err, syscall.ECONNRESET); reset != (id == "silent") {
			t.Errorf("%s: %v", id, err)
		}
	}
}
