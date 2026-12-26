package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testSpare: a spare sandbox starts on a node whose vCPUs are booked, all its
// threads stay behind everything else on the host (also after the node
// restarts), and it ends when an ordinary sandbox waits for its room.
func testSpare(t *testing.T, c *cluster) {
	n := c.nodes[1] // 8 vCPUs, 18 GiB, 2 sandboxes; the shared sandbox is on node 1
	first := c.newSandbox(t, "--type", "4c4g", "--node", n.id, "--fail-fast")
	done := make(chan result, 1)
	t0 := time.Now()
	go func() {
		for {
			r := c.cliT(t, 8*time.Minute, "run", "--spare", "--type", "6c8g", "--node", n.id, "--fail-fast", "--",
				"bash", "-c", "echo working; for i in $(seq 6); do (while :; do :; done) & done; wait")
			// The other lanes keep this host busy at times: rightly refused.
			if !strings.Contains(r.err, "no idle CPU") || time.Since(t0) > 5*time.Minute {
				done <- r
				return
			}
			time.Sleep(2 * time.Second)
		}
	}()
	id := ""
	waitFor(t, 8*time.Minute, time.Second, "the spare sandbox works", func() (bool, string) {
		select {
		case r := <-done:
			t.Fatalf("run --spare ended early: %v", r)
		default:
		}
		for _, s := range list(c.api(t, "GET", "/sandboxes", nil).json(), "sandboxes") {
			if get(s, "placement.spare") == true {
				id = gets(s, "id")
			}
		}
		return id != "" && cpuSeconds(qemuPID(id)) > 15, id
	})
	t.Logf("spare sandbox at work after %s", time.Since(t0).Round(100*time.Millisecond))
	idle := func(when string) {
		pid := qemuPID(id)
		tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*", pid))
		expect(t, len(tasks) > 6, "%s: qemu %d has %d threads", when, pid, len(tasks))
		for _, p := range tasks {
			if f := statFields(p); len(f) > 38 && f[38] != "5" {
				t.Errorf("%s: thread %s has scheduling policy %s, not SCHED_IDLE", when, p, f[38])
			}
		}
		cg, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
		b, _ := os.ReadFile(filepath.Join("/sys/fs/cgroup", strings.TrimSpace(strings.TrimPrefix(string(cg), "0::")), "cpu.idle"))
		t.Logf("%s: %d threads, cpu.idle %s in %s", when, len(tasks), strings.TrimSpace(string(b)), strings.TrimSpace(string(cg)))
	}
	idle("running")
	r := c.cli(t, "new", "--spare", "--type", "small", "--node", n.id, "--fail-fast")
	expect(t, r.code != 0 && strings.Contains(r.out+r.err, "maximum of 2 sandboxes"), "a third sandbox on a node for two: %v", r)

	c.killNode(t, n)
	c.startNode(t, n)
	waitFor(t, time.Minute, time.Second, "ready after the node's restart", func() (bool, string) { s := c.state(t, id); return s == "running" || s == "ready", s })
	idle("after a node restart")

	// 4 + 8 GiB are taken and so are both places: the next one needs the spare one's.
	t0 = time.Now()
	next := c.newSandbox(t, "--type", "2c8g", "--node", n.id)
	t.Logf("the sandbox that needed its room was ready after %s", time.Since(t0).Round(100*time.Millisecond))
	select {
	case r := <-done:
		expect(t, r.code == 125 && strings.Contains(r.out+r.err, "to make room for another sandbox"), "run --spare: %v", r)
	case <-time.After(time.Minute):
		t.Error("run --spare did not end with its sandbox")
	}
	expect(t, qemuPID(id) == 0, "the spare sandbox's qemu still runs")
	c.sh(t, next, "true")

	// Two at a time, and both end for one that needs the room of both.
	for _, id := range []string{first, next} {
		c.cli(t, "delete", id, "--yes")
	}
	var spares []string
	for range 2 {
		spares = append(spares, c.newSandbox(t, "--spare", "--type", "2c6g", "--node", n.id))
	}
	for _, id = range spares {
		c.sh(t, id, "true")
		idle("two at a time")
	}
	c.sh(t, c.newSandbox(t, "--type", "8c14g", "--node", n.id), "true")
	for _, id := range spares {
		expect(t, qemuPID(id) == 0, "the qemu of spare sandbox %s still runs", id)
	}
}

// statFields are the fields of a /proc/.../stat from the state on.
func statFields(proc string) []string {
	b, _ := os.ReadFile(proc + "/stat")
	return strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
}

// cpuSeconds is the CPU time of a process.
func cpuSeconds(pid int) float64 {
	f := statFields(fmt.Sprintf("/proc/%d", pid))
	var user, system float64
	if len(f) > 12 {
		fmt.Sscan(f[11], &user)
		fmt.Sscan(f[12], &system)
	}
	return (user + system) / 100
}
