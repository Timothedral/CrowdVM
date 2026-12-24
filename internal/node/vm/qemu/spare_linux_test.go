package qemu

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

// policy reads field 41 of /proc/.../stat ("" when the thread is gone).
func policy(t *testing.T, proc string) string {
	b, err := os.ReadFile(proc + "/stat")
	if err != nil {
		return ""
	}
	return strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))[38]
}
