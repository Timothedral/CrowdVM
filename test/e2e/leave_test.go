package e2e

import (
	"strings"
	"testing"
	"time"
)

// testLeave: the owner of node 2 turns sharing off with a grace period. An
// agent that waits for a command there is woken at once, the sandbox moves with
// its files, and the next command says so. Off without a grace period frees the
// node right away.
func testLeave(t *testing.T, c *cluster) {
	n1, n2 := c.nodes[0], c.nodes[1]
	offer := func(n *node, v string) {
		t.Helper()
		c.nodeCmd(t, n, 30*time.Second, "config", "set", "offer", v)
	}
	defer offer(n2, "full")
	onNode2 := func() string { // not pinned with --node: a pinned one could not move
		t.Helper()
		c.nodeCmd(t, n1, 30*time.Second, "config", "set", "paused", "true")
		defer c.nodeCmd(t, n1, 30*time.Second, "config", "set", "paused", "false")
		time.Sleep(time.Second)
		id := c.newSandbox(t, "--fail-fast")
		expect(t, c.nodeOf(t, id) == n2.id, "runs on %s", c.nodeOf(t, id))
		return id
	}
	id := onNode2()
	c.sh(t, id, "echo precious > /home/user/work; sync")
	r := c.cli(t, "exec", id, "--detach", "--json=false", "sleep 3000")
	pid := strings.TrimSpace(r.ok(t).out)

	woken := make(chan result, 1)
	go func() { woken <- c.cliT(t, 5*time.Minute, "wait", id, pid) }()
	time.Sleep(3 * time.Second)
	t0 := time.Now()
	offer(n2, "off 75s")
	select {
	case r := <-woken:
		t.Logf("the wait ended after %s: %s", time.Since(t0).Round(100*time.Millisecond), r.err)
		expect(t, r.code == 124 && strings.Contains(r.err, id) && strings.Contains(r.err, "crowdvm resume"), "wait: %v", r)
	case <-time.After(time.Minute):
		t.Fatal("the wait did not end")
	}
	r = c.execR(t, id, "pgrep -fx 'sleep 3000'")
	expect(t, r.code == 0 && strings.Contains(r.err, "crowdvm resume"), "a command before the move: %v", r)

	waitFor(t, 4*time.Minute, time.Second, "moved to node 1", func() (bool, string) {
		return c.nodeOf(t, id) == n1.id && c.state(t, id) == "ready", c.state(t, id)
	})
	t.Logf("at work again on the other node %s after the switch (75 s of them grace)", time.Since(t0).Round(time.Second))
	r = c.execR(t, id, "cat /home/user/work; pgrep -fx 'sleep 3000' || echo gone")
	expect(t, r.code == 0 && strings.Contains(r.out, "precious") && strings.Contains(r.out, "gone") && strings.Contains(r.err, "moved"), "after the move: %v\nstdout %q\nstderr %q", r, r.out, r.err)
	r = c.execR(t, id, "true")
	expect(t, !strings.Contains(r.err, "moved"), "said twice: %v", r)

	c.deleteSandbox(t, id)

	// Without a grace period. Node 2 again: node 1 has the lane's main sandbox.
	offer(n2, "half")
	waitFor(t, 30*time.Second, 200*time.Millisecond, "node 2 takes sandboxes again, with half its size", func() (bool, string) {
		n := c.cli(t, "nodes", "info", n2.id).ok(t).last()
		return get(n, "node.disabled") == false && get(n, "node.capacity.vcpu") == 4.0, gets(n, "node.capacity.vcpu")
	})
	id = onNode2()
	c.sh(t, id, "echo precious > /home/user/work; sync")
	t0 = time.Now()
	offer(n2, "off")
	waitFor(t, 2*time.Minute, 200*time.Millisecond, "node 2 is free", func() (bool, string) { return qemuPID(id) == 0 || c.nodeOf(t, id) == n1.id, "" })
	t.Logf("off now: the machine was free after %s", time.Since(t0).Round(100*time.Millisecond))
	waitFor(t, 3*time.Minute, time.Second, "moved to node 1", func() (bool, string) {
		return c.nodeOf(t, id) == n1.id && c.state(t, id) == "ready", c.state(t, id)
	})
	expect(t, strings.Contains(c.sh(t, id, "cat /home/user/work"), "precious"), "the file is gone")
	c.deleteSandbox(t, id)
}
