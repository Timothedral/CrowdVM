package mux

import (
	"time"

	"golang.org/x/sys/unix"
)

// sndbufMax is the largest send buffer a program may ask for on a Linux with
// default settings (net.core.wmem_max).
const sndbufMax = 208 << 10

// apply gives the caps to the kernel.
func (p *pacedConn) apply(in, out int) bool {
	return p.raw.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_WINDOW_CLAMP, in)
		// A send buffer of our own ends the kernel's tuning, until SO_BUF_LOCK
		// gives it back. So: ours for a small cap, the kernel's for a larger
		// one, and always the kernel's before Linux 5.14, which cannot give back.
		p.sndbuf = 0
		size := int(float64(out) / p.fill)
		if unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_BUF_LOCK, 0) == nil && size/2 <= sndbufMax {
			if unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF, size/2) == nil { // the kernel doubles it
				p.sndbuf = size
			}
		}
	}) == nil
}

func (p *pacedConn) info() (pacedInfo, bool) {
	var i *unix.TCPInfo
	var err error
	if p.raw.Control(func(fd uintptr) { i, err = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO) }) != nil || err != nil {
		return pacedInfo{}, false
	}
	us := func(v uint32) time.Duration { return time.Duration(v) * time.Microsecond }
	return pacedInfo{received: i.Bytes_received, acked: i.Bytes_acked, rtt: us(i.Rtt), rcvRTT: us(i.Rcv_rtt),
		held: int(i.Unacked*i.Snd_mss + i.Notsent_bytes), sndbufFull: i.Sndbuf_limited}, true
}
