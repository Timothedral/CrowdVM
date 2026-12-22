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
// elsewhere (schedTimes).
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

// schedTimes adds up how long all threads of pid ran and how long they were
// ready to run but had no CPU, in ns (/proc/<pid>/task/*/schedstat). A thread
// that ends takes its share along; qemu's vCPU threads live as long as it.
func schedTimes(pid int) (run, wait uint64) {
	if pid <= 0 {
		return 0, 0
	}
	tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/schedstat", pid))
	for _, t := range tasks {
		b, _ := os.ReadFile(t)
		if f := strings.Fields(string(b)); len(f) == 3 {
			r, _ := strconv.ParseUint(f[0], 10, 64)
			w, _ := strconv.ParseUint(f[1], 10, 64)
			run, wait = run+r, wait+w
		}
	}
	return run, wait
}
