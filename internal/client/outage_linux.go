package client

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// limitUnacked ends a connection whose peer has not acknowledged sent data
// for 30 s. Keep-alives do not cover that case: they rest while data is
// under way.
func limitUnacked(_, _ string, rc syscall.RawConn) error {
	return rc.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int((30 * time.Second).Milliseconds()))
	})
}
