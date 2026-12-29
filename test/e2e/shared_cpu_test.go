package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// testSharedCPU: an ordinary sandbox starts, unasked, on a node whose vCPUs are
// all booked but idle. When both want the whole CPU, the booked one gets most of
// it and the other one still answers.
func testSharedCPU(t *testing.T, c *cluster) {
	n := c.nodes[1] // 8 vCPUs, 18 GiB, 2 sandboxes
	booked := c.newSandbox(t, "--type", "8c4g", "--node", n.id, "--fail-fast")
	var r result
	t0 := time.Now()
	// First the booked one counts as busy, and the other lanes keep this host busy at times.
	waitFor(t, 5*time.Minute, 2*time.Second, "a sandbox on idle CPU", func() (bool, string) {
		r = c.cliT(t, 3*time.Minute, "new", "--json", "--type", "4c4g", "--node", n.id, "--fail-fast")
		return r.code == 0 || !strings.Contains(r.out+r.err, "too little of its CPU is idle"), r.out + r.err
	})
	r.ok(t)
	shared := fmt.Sprint(r.event("ready")["id"])
	c.cleanupSandbox(t, shared)
	t.Logf("started after %s", time.Since(t0).Round(time.Second))
	sb := c.api(t, "GET", "/sandboxes/"+shared, nil).json()
	expect(t, get(sb, "sandbox.sharedCpu") == true, "sharedCpu: %v", sb)

	// Four threads for twelve vCPUs that all work.
	low, high := qemuPID(shared), qemuPID(booked)
	for _, pid := range []int{low, high} {
		if out, err := exec.Command("taskset", "-a", "-c", "-p", "0-3", fmt.Sprint(pid)).CombinedOutput(); err != nil {
			t.Fatalf("taskset: %v %s", err, out)
		}
	}
	for id, vcpu := range map[string]int{booked: 8, shared: 4} {
		c.sh(t, id, fmt.Sprintf("for i in $(seq %d); do nohup sh -c 'while :; do :; done' >/dev/null 2>&1 & done", vcpu))
	}
	time.Sleep(5 * time.Second)
	a, b := cpuSeconds(high), cpuSeconds(low)
	t1 := time.Now()
	for time.Since(t1) < 20*time.Second {
		c.sh(t, shared, "true")
		time.Sleep(time.Second)
	}
	secs := time.Since(t1).Seconds()
	a, b = (cpuSeconds(high)-a)/secs, (cpuSeconds(low)-b)/secs
	t.Logf("of 4 threads the booked one (8 vCPUs) got %.2f, the other (4 vCPUs) %.2f", a, b)
	// By weight it is 12 to 1 where the node is an installed service, less where
	// this test itself runs with a low weight.
	expect(t, a > b && b > 0.1, "booked %.2f threads, shared %.2f", a, b)
	cg, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", low))
	w, _ := os.ReadFile(filepath.Join("/sys/fs/cgroup", strings.TrimSpace(strings.TrimPrefix(string(cg), "0::")), "cpu.weight"))
	if got, want := strings.TrimSpace(string(w)), fmt.Sprint(max(1, 100*4/(3*runtime.NumCPU()))); got != want && strings.Contains(string(cg), "/run-") {
		t.Errorf("cpu.weight %s, want %s", got, want)
	}
}
