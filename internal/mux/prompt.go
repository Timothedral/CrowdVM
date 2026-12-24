package mux

import (
	"encoding/binary"
	"net"
	"syscall"
)

// A session has one TCP connection for bulk data and small calls alike, so a
// small call waits for everything that was written before it. These two keep
// that queue short without slowing the bulk data down.

// unsentMax is what the kernel may hold of a connection beyond what is on
// its way: 2 ms at 1 Gbit/s. Without a limit it holds as much again as is on its
// way. Measured at 50 Mbit/s: a small call next to a transfer took 169 ms, now
// 82 ms, 44 ms of it the link's own queue; the transfer is as fast as before.
const unsentMax = 256 << 10

// unsentMaxGuest is that of PromptGuest.
const unsentMaxGuest = 16 << 10

// Prompt (for net.Dialer and net.ListenConfig) limits the unsent data in the
// kernel. No-op outside Linux.
func Prompt(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) { limitUnsent(fd, unsentMax) })
}

// PromptGuest is Prompt for the guest's end of its channel. That one shares the
// link with other sandboxes, so the same bytes take longer to leave.
func PromptGuest(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) { limitUnsent(fd, unsentMaxGuest) })
}

const yamuxHeader = 12

// oneWrite sends the header of a yamux frame together with its body. yamux
// writes them one by one: two packets, two websocket frames or TLS records and
// two system calls for each. Only yamux's send loop writes to it.
type oneWrite struct {
	net.Conn
	buf []byte // a header that waits for its body
}

// OneWrite wraps the connection below a yamux session.
func OneWrite(c net.Conn) net.Conn { return &oneWrite{Conn: c} }

// Unwrap gives the conn below.
func (c *oneWrite) Unwrap() net.Conn { return c.Conn }

func (c *oneWrite) Write(p []byte) (int, error) {
	if len(c.buf) == 0 {
		// Version 0, type 0 (data) and a length: yamux writes the body next.
		if len(p) == yamuxHeader && p[0] == 0 && p[1] == 0 && binary.BigEndian.Uint32(p[8:]) > 0 {
			c.buf = append(c.buf, p...)
			return len(p), nil
		}
		return c.Conn.Write(p)
	}
	c.buf = append(c.buf, p...)
	_, err := c.Conn.Write(c.buf)
	if c.buf = c.buf[:0]; cap(c.buf) > 64<<10 {
		c.buf = nil // a rare large frame
	}
	if err != nil {
		return 0, err
	}
	return len(p), nil
}
