package node

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// probeCore returns the CPU time coreWork takes now (about half a
// millisecond). CPU time, not wall time: waiting for a CPU is counted
// elsewhere (threadTimes).
func probeCore() time.Duration {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	coreWork() // fills the caches, raises the clock
	var a, b unix.Timespec
	if unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &a) != nil {
		return 0
	}
	coreWork()
	if unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &b) != nil {
		return 0
	}
	return time.Duration(b.Nano() - a.Nano())
}

// threadTimes are the times of all threads of pid (/proc/<pid>/task/*/schedstat).
func threadTimes(pid int) map[string]threadTime {
	tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/schedstat", pid))
	out := map[string]threadTime{}
	for _, t := range tasks {
		var v threadTime
		b, _ := os.ReadFile(t)
		if n, _ := fmt.Sscan(string(b), &v.run, &v.wait); n == 2 {
			out[filepath.Base(filepath.Dir(t))] = v
		}
	}
	return out
}

// residentBytes is what a VM holds of the host's memory (0: not known).
func residentBytes(pid int) int64 {
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if f := strings.Fields(string(b)); len(f) > 1 {
		pages, _ := strconv.ParseInt(f[1], 10, 64)
		return pages * int64(os.Getpagesize())
	}
	return 0
}

// cpuMHz is the mean clock of all cores now, 0 where /proc/cpuinfo has none.
func cpuMHz() float64 {
	b, _ := os.ReadFile("/proc/cpuinfo")
	var sum, n float64
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, _ := strings.Cut(l, ":"); strings.TrimSpace(k) == "cpu MHz" {
			x, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
			sum, n = sum+x, n+1
		}
	}
	return sum / max(n, 1)
}
