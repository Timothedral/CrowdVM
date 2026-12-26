package mux

import (
	"net"
	"net/http"
	"testing"

	"golang.org/x/sys/unix"
)

// Linux does not hand the options of a Multipath TCP listener, Go's default,
// to the connections it accepts.
func TestListenIsPatient(t *testing.T) {
	l, err := Listen(t.Context(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	wantPatient(t, s)
}

// The node's own session too: TCP must not end it before the session does.
func TestDialIsPatient(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := dialHTTP.Transport.(*http.Transport).DialContext(t.Context(), "tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	wantPatient(t, c)
}

func wantPatient(t *testing.T, c net.Conn) {
	t.Helper()
	raw, _ := c.(*net.TCPConn).SyscallConn()
	raw.Control(func(fd uintptr) {
		if v, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT); err != nil || v != unsentMax {
			t.Errorf("TCP_NOTSENT_LOWAT %d, %v", v, err)
		}
		ms, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, tcpRTOMaxMS)
		if err != nil {
			return // Linux before 6.15
		}
		if v, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT); err != nil || ms != 2000 || v != int(2*GapMax.Milliseconds()) {
			t.Errorf("TCP_RTO_MAX_MS %d, TCP_USER_TIMEOUT %d, %v", ms, v, err)
		}
	})
}
