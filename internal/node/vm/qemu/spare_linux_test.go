package qemu

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Threads and children that come later have the priority too, and the node's
// own threads keep theirs.
func TestStartIdle(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 30 & cat <&3; wait")
	r, w, _ := os.Pipe()
	defer w.Close()
	cmd.ExtraFiles = []*os.File{r} // as qemu's sockets
	cmd.SysProcAttr = sysProcAttr()
	if err := startIdle(cmd); err != nil {
		t.Fatal(err)
	}
	defer func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() }()
	pid := cmd.Process.Pid
	var kids []byte
	for end := time.Now().Add(20 * time.Second); len(strings.Fields(string(kids))) < 2; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("children of the shell: %q", kids)
		}
		kids, _ = os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", pid, pid)) // the command runs under the pid we know
	}
	for _, p := range append(strings.Fields(string(kids)), fmt.Sprint(pid)) {
		if got := policy(t, "/proc/"+p); got != "5" {
			t.Errorf("process %s has scheduling policy %s, not SCHED_IDLE", p, got)
		}
	}
	cg, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	idle, _ := os.ReadFile(filepath.Join("/sys/fs/cgroup", strings.TrimSpace(strings.TrimPrefix(string(cg), "0::")), "cpu.idle"))
	if idleScope() != nil && strings.TrimSpace(string(idle)) != "1" {
		t.Errorf("cgroup %s has cpu.idle %q", cg, idle)
	}
	var left []string
	for range 100 { // the thread that started it is ending
		left = nil
		tasks, _ := filepath.Glob("/proc/self/task/*")
		for _, p := range tasks {
			if policy(t, p) == "5" {
				left = append(left, p)
			}
		}
		if len(left) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(left) > 0 {
		b, _ := os.ReadFile(left[0] + "/wchan")
		t.Errorf("pid %d: threads left at SCHED_IDLE: %v (%s)", os.Getpid(), left, b)
	}
}

// What starts later has the lower priority too, and the node's threads keep theirs.
func TestStartLower(t *testing.T) {
	t.Run("scope", func(t *testing.T) { testStartLower(t, true) })
	t.Run("nice", func(t *testing.T) { testStartLower(t, false) })
}

func testStartLower(t *testing.T, scoped bool) {
	own := nice(t, "/proc/self")
	cmd := exec.Command("sh", "-c", `sleep 30 & echo $! "$1"; wait`, "sh", "${HOME}")
	cmd.SysProcAttr = sysProcAttr()
	out, _ := cmd.StdoutPipe()
	if scoped {
		if weightScope() == nil {
			t.Skip("no systemd scopes here")
		}
	} else {
		defer func(f func() []string) { weightScope = f }(weightScope)
		weightScope = func() []string { return nil }
	}
	vcpu := max(1, 3*runtime.NumCPU()/4)
	if err := startLower(cmd, vcpu); err != nil {
		t.Fatal(err)
	}
	defer func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() }()
	var kid int
	var arg string
	if _, err := fmt.Fscan(out, &kid, &arg); err != nil || arg != "${HOME}" {
		t.Fatal(arg, err)
	}
	if scoped {
		cg, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", kid))
		w, _ := os.ReadFile(filepath.Join("/sys/fs/cgroup", strings.TrimSpace(strings.TrimPrefix(string(cg), "0::")), "cpu.weight"))
		want := max(1, 100*vcpu/(3*runtime.NumCPU()))
		if got, _ := strconv.Atoi(strings.TrimSpace(string(w))); got != want && got != want-1 { // the kernel rounds
			t.Errorf("cgroup %s has cpu.weight %q, not %d", cg, w, want)
		}
		own, _ := os.ReadFile("/proc/self/cgroup")
		if filepath.Dir(string(cg)) != filepath.Dir(string(own)) {
			t.Errorf("cgroup %s is no neighbour of %s", cg, own)
		}
		return
	}
	for _, p := range []int{cmd.Process.Pid, kid} {
		if got := nice(t, fmt.Sprint("/proc/", p)); got != min(own+5, 19) {
			t.Errorf("process %d has niceness %d, this one %d", p, got, own)
		}
	}
	if got := nice(t, "/proc/self"); got != own {
		t.Errorf("this process went from niceness %d to %d", own, got)
	}
}

func nice(t *testing.T, proc string) int {
	b, err := os.ReadFile(proc + "/stat")
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))[16])
	return n
}

// policy reads field 41 of /proc/.../stat ("" when the thread is gone).
func policy(t *testing.T, proc string) string {
	b, err := os.ReadFile(proc + "/stat")
	if err != nil {
		return ""
	}
	return strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))[38]
}
