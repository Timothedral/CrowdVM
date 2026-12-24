package mux

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/yamux"
)

type countWrites struct {
	net.Conn
	n atomic.Int64
}

func (c *countWrites) Write(p []byte) (int, error) { c.n.Add(1); return c.Conn.Write(p) }

// A frame leaves in one write, and a peer without OneWrite reads the same.
func TestOneWrite(t *testing.T) {
	a, b := net.Pipe()
	cw := &countWrites{Conn: a}
	cfg := Config()
	cfg.EnableKeepAlive = false
	client, err := yamux.Client(OneWrite(cw), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := yamux.Server(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go func() {
		s, err := server.Accept()
		if err == nil {
			io.Copy(s, s)
			s.Close()
		}
	}()
	s, err := client.Open()
	if err != nil {
		t.Fatal(err)
	}
	want := bytes.Repeat([]byte("0123456789abcdef"), 5<<10) // 80 KiB: more than the buffer that is kept
	before := cw.n.Load()
	if _, err := s.Write(want); err != nil {
		t.Fatal(err)
	}
	if n := cw.n.Load() - before; n != 1 {
		t.Errorf("one frame left in %d writes", n)
	}
	if _, err := s.Write([]byte("end")); err != nil {
		t.Fatal(err)
	}
	s.Close()
	got, err := io.ReadAll(s)
	if err != nil || !bytes.Equal(got, append(want, "end"...)) {
		t.Errorf("echo: %d bytes, %v", len(got), err)
	}
}

// BenchmarkSession sends 32 KiB frames (io.Copy's) over a node session as it
// is: TCP, websocket, yamux.
func BenchmarkSession(b *testing.B) {
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, err := Accept(w, r)
		if err != nil {
			return
		}
		c, err := s.Accept()
		if err != nil {
			return
		}
		io.Copy(io.Discard, struct{ io.Reader }{c})
		c.Close()
		<-s.CloseChan()
	}))
	defer hs.Close()
	s, err := Dial(b.Context(), "ws"+strings.TrimPrefix(hs.URL, "http"), nil)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	c, err := s.Open()
	if err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, 32<<10)
	b.SetBytes(int64(len(buf)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := c.Write(buf); err != nil {
			b.Fatal(err)
		}
	}
	c.Close()
	io.Copy(io.Discard, c)
}
