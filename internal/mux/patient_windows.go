package mux

import "syscall"

const tcpMaxRT = 5 // TCP_MAXRT: seconds until TCP gives up

// Patient: see patient_linux.go. Windows gives a connection up after five
// tries by default, which is sooner than a link here is back.
func Patient(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_TCP, tcpMaxRT, int(2*GapMax.Seconds()))
	})
}
