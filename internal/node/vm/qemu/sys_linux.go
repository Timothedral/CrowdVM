package qemu

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

func defaultAccel() string {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return "tcg"
	}
	f.Close()
	return "kvm"
}

// qmpEndpoint returns the -qmp argument and the address to dial for a VM dir.
func qmpEndpoint(dir string) (arg, network, addr string, err error) {
	p := filepath.Join(dir, "qmp.sock")
	if len(p) > 100 { // sun_path limit
		sum := sha256.Sum256([]byte(dir))
		p = filepath.Join(os.TempDir(), fmt.Sprintf("crowdvm-qmp-%x.sock", sum[:8]))
	}
	os.Remove(p)
	return "unix:" + p + ",server=on,wait=off", "unix", p, nil
}

// sysProcAttr detaches qemu from the node's process group so VMs survive a
// node restart (they are adopted again) and terminal signals.
func sysProcAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

// startIdle starts cmd so that it only runs on CPUs nothing else wants, with
// every thread it will ever have. Both settings live in the kernel, so they
// outlast this process.
//
//   - SCHED_IDLE, which new threads inherit. It only counts within a cgroup:
//     programs in other ones would still have to share the CPU with this one.
//   - A systemd scope with cpu.idle, where systemd-run works: behind those too.
func startIdle(cmd *exec.Cmd) error {
	if run := idleScope(); run != nil {
		cmd.Args = append(run, append([]string{cmd.Path}, cmd.Args[1:]...)...)
		cmd.Path = run[0]
	}
	return startAtIdle(cmd)
}

func startAtIdle(cmd *exec.Cmd) error {
	done := make(chan error)
	go func() {
		// An unprivileged thread cannot leave SCHED_IDLE again. This one is
		// never unlocked, so it ends with the goroutine.
		runtime.LockOSThread()
		if unix.Gettid() == os.Getpid() { // the main thread would stay, and it takes the signals
			defer runtime.UnlockOSThread()
			done <- startAtIdle(cmd) // on another one, as this is taken
			return
		}
		err := unix.SchedSetAttr(0, &unix.SchedAttr{Size: unix.SizeofSchedAttr, Policy: unix.SCHED_IDLE}, 0)
		if err == nil {
			err = cmd.Start()
		}
		done <- err
	}()
	return <-done
}

// idleScope is the command that runs another one in place (same pid, same
// files) in an idle scope; nil without a systemd (252 or later) that does it.
var idleScope = sync.OnceValue(func() []string {
	path, err := exec.LookPath("systemd-run")
	if err != nil {
		return nil
	}
	run := []string{path, "--scope", "--quiet", "--collect", "--property=CPUWeight=idle"}
	if os.Geteuid() != 0 {
		run = append(run, "--user")
	}
	run = append(run, "--")
	if exec.Command(run[0], append(run[1:], "true")...).Run() != nil {
		return nil
	}
	return run[:len(run):len(run)]
})

// pidIsOurs reports whether pid is a live process whose command line
// contains marker (guards against pid reuse before killing).
func pidIsOurs(pid int, marker string) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	return err == nil && bytes.Contains(b, []byte(marker))
}
