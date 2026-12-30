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

func canShareGPU() error { return nil }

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
		inScope(cmd, run)
	}
	return startOnThread(cmd, func() error {
		return unix.SchedSetAttr(0, &unix.SchedAttr{Size: unix.SizeofSchedAttr, Policy: unix.SCHED_IDLE}, 0)
	})
}

// startLower starts cmd, a VM with vcpu vCPUs, with about a third of the CPU
// weight per vCPU of the VMs that booked theirs. Unlike at idle it always gets
// enough to stay connected. Those are all in the node's cgroup, which has weight
// 100, so a systemd scope gets its part of that. Without systemd it is 5 nicer,
// which programs that set the niceness of others (ananicy) may undo.
func startLower(cmd *exec.Cmd, vcpu int) error {
	if run := weightScope(); run != nil {
		w := max(1, 100*vcpu/(3*runtime.NumCPU()))
		inScope(cmd, append(run, fmt.Sprintf("--property=CPUWeight=%d", w), "--"))
		return cmd.Start()
	}
	return startOnThread(cmd, func() error {
		if p, err := unix.Getpriority(unix.PRIO_PROCESS, 0); err == nil { // the kernel's 20-nice
			_ = unix.Setpriority(unix.PRIO_PROCESS, 0, min(20-p+5, 19))
		}
		return nil
	})
}

// startOnThread starts cmd from a thread that prepare has changed; cmd inherits that.
func startOnThread(cmd *exec.Cmd, prepare func() error) error {
	done := make(chan error)
	go func() {
		// An unprivileged thread cannot take that back. This one is
		// never unlocked, so it ends with the goroutine.
		runtime.LockOSThread()
		if unix.Gettid() == os.Getpid() { // the main thread would stay, and it takes the signals
			defer runtime.UnlockOSThread()
			done <- startOnThread(cmd, prepare) // on another one, as this is taken
			return
		}
		err := prepare()
		if err == nil {
			err = cmd.Start()
		}
		done <- err
	}()
	return <-done
}

// idleScope is the command that runs another one in place (same pid, same
// files) in an idle scope; nil without a systemd (252 or later) that does it.
// Weights only count between neighbours, so the scope must be one of this
// process's own cgroup, where the other VMs are.
var idleScope = sync.OnceValue(func() []string { return scope("--property=CPUWeight=idle", "--") })

// weightScope is the same with a CPU weight, which follows with "--".
var weightScope = sync.OnceValue(func() []string {
	if scope("--property=CPUWeight=10", "--") == nil {
		return nil
	}
	return scope()
})

func scope(args ...string) []string {
	path, err := exec.LookPath("systemd-run")
	if err != nil {
		return nil
	}
	run := []string{path, "--scope", "--quiet", "--collect", "--slice-inherit"}
	if os.Geteuid() != 0 {
		run = append(run, "--user")
	}
	// From 254 on it replaces ${NAME} in the command, unless told not to.
	if exec.Command(path, "--expand-environment=no", "--version").Run() == nil {
		run = append(run, "--expand-environment=no")
	}
	run = append(run, args...)
	if len(args) > 0 {
		own, _ := os.ReadFile("/proc/self/cgroup")
		its, err := exec.Command(run[0], append(run[1:], "cat", "/proc/self/cgroup")...).Output()
		if err != nil || filepath.Dir(string(its)) != filepath.Dir(string(own)) {
			return nil
		}
	}
	return run[:len(run):len(run)]
}

// inScope makes cmd run through run.
func inScope(cmd *exec.Cmd, run []string) {
	cmd.Args = append(run, append([]string{cmd.Path}, cmd.Args[1:]...)...)
	cmd.Path = run[0]
}

// pidIsOurs reports whether pid is a live process whose command line
// contains marker (guards against pid reuse before killing).
func pidIsOurs(pid int, marker string) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	return err == nil && bytes.Contains(b, []byte(marker))
}
