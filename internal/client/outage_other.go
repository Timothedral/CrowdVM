//go:build !linux

package client

import "syscall"

// limitUnacked: Linux only. Windows gives up on unacknowledged data after
// about 20 s by itself. macOS takes minutes; there only the silence of a stream
// (follow.go) is noticed sooner.
func limitUnacked(_, _ string, _ syscall.RawConn) error { return nil }
