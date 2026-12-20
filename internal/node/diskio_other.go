//go:build !linux

package node

import "time"

// Disk and process I/O counters are only read on Linux.

func dataDisk(string) string                     { return "" }
func diskBytes(string) (rd, wr uint64, ok bool)  { return 0, 0, false }
func uptime() time.Duration                      { return 0 }
func procIO(int) (ticks, rd, wr uint64, ok bool) { return }
