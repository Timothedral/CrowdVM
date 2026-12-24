package mux

import (
	"syscall"

	"golang.org/x/sys/unix"
)

const tcpRTOMaxMS = 44 // TCP_RTO_MAX_MS, Linux 6.15

// Patient (for net.Dialer and net.ListenConfig) makes TCP try again every 2 s
// on a silent link. By default it doubles its pauses, and a link that is back
// after 45 s stays unused for up to 30 s more. (Before Linux 6.15 it still does.)
// It is Prompt too.
func Patient(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		limitUnsent(fd, unsentMax)
		if unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, tcpRTOMaxMS, 2000) == nil {
			// It gives up after 15 tries. The session decides that, not TCP.
			_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(2*GapMax.Milliseconds()))
		}
	})
}
