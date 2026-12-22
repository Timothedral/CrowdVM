package mux

import (
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

// gapConn holds back what arrives while link is taken, like TCP on a silent link.
type gapConn struct {
	net.Conn
	link chan struct{}
}

func (c gapConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.link <- struct{}{}
	<-c.link
	return n, err
}

// A POST that a gap holds up must not end in EOF because the other side has
// closed the idle stream it went out on: nobody may send it again.
func TestPostSurvivesAGapAfterAnIdleStream(t *testing.T) {
	a, b := net.Pipe()
	link := make(chan struct{}, 1)
	srv, _ := yamux.Server(gapConn{a, link}, Config())
	cli, _ := yamux.Client(b, Config())
	defer cli.Close()
	defer srv.Close()
	hs := &http.Server{IdleTimeout: 200 * time.Millisecond, // Serve's 30 s, shorter
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(w, r.Body) })}
	go hs.Serve(srv)
	c := Client(cli)
	for range 2 {
		resp, err := c.Post("http://peer/", "text/plain", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(resp.Body); string(b) != "x" || err != nil {
			t.Fatalf("answer %q, %v", b, err)
		}
		resp.Body.Close()
		time.Sleep(50 * time.Millisecond) // the stream is idle
		link <- struct{}{}
		time.AfterFunc(400*time.Millisecond, func() { <-link })
	}
}

// timedOut is a connection that TCP gives up.
type timedOut struct {
	net.Conn
	after chan struct{}
}

func (c timedOut) Read([]byte) (int, error) {
	<-c.after
	return 0, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ETIMEDOUT}
}

// Serve ends with such a session, or a guest would never dial again.
func TestServeEndsWhenTCPTimesOut(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	go io.Copy(io.Discard, b)
	c := timedOut{a, make(chan struct{})}
	s, _ := yamux.Server(c, Config())
	done := make(chan struct{})
	go func() { Serve(s, http.NotFoundHandler()); close(done) }()
	close(c.after)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve still waits for streams")
	}
}
