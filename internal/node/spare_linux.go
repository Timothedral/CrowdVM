package node

import (
	"time"

	"golang.org/x/sys/unix"
)

// processCPU is the CPU time all threads of pid have used (0: not known).
func processCPU(pid int) time.Duration {
	var ts unix.Timespec
	if pid <= 0 || unix.ClockGettime(int32(^pid<<3|2), &ts) != nil { // clock_getcpuclockid(3)
		return 0
	}
	return time.Duration(ts.Nano())
}
