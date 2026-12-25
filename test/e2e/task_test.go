package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testTask: tasks share a spare sandbox, get more RAM when they need it, and
// start again when the sandbox makes way for an ordinary one.
func testTask(t *testing.T, c *cluster) {
	bucket := func() (id, node string) {
		for _, s := range list(c.api(t, "GET", "/sandboxes", nil).json(), "sandboxes") {
			if gets(s, "name") == "crowdvm tasks" && qemuPID(gets(s, "id")) > 0 {
				id, node = gets(s, "id"), gets(s, "nodeId")
			}
		}
		return id, node
	}
	t.Cleanup(func() {
		if id, _ := bucket(); id != "" {
			c.cli(t, "delete", id, "--yes")
		}
	})
	dir := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "in.txt"), []byte("pushed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	c.cliT(t, 8*time.Minute, "task", "--", "true").ok(t)
	t.Logf("the first task, with the start of its sandbox: %s", time.Since(t0).Round(100*time.Millisecond))
	id, _ := bucket()

	const n = 4
	out := make(chan result, n)
	t0 = time.Now()
	for i := range n {
		go func() {
			out <- c.cli(t, "task", "--push", dir, "--", fmt.Sprintf("cat in.txt; echo %d > out.txt; sleep 4; cat out.txt; hostname; pwd", i))
		}()
	}
	hosts, dirs, nums := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for range n {
		r := <-out
		l := strings.Split(strings.TrimSpace(r.ok(t).out), "\n")
		if len(l) != 4 || l[0] != "pushed" {
			t.Fatalf("task: %v", r)
		}
		nums[l[1]], hosts[l[2]], dirs[l[3]] = true, true, true
	}
	took := time.Since(t0)
	t.Logf("%d tasks of 4 s at once: %s", n, took.Round(100*time.Millisecond))
	expect(t, len(hosts) == 1 && len(dirs) == n && len(nums) == n && took < 15*time.Second, "%d sandboxes, folders %v, outputs %v, %s", len(hosts), dirs, nums, took)

	t0 = time.Now()
	r := c.cli(t, "task", "--push", dir, "--", "ls; exit 3")
	t.Logf("one more: %s", time.Since(t0).Round(100*time.Millisecond))
	expect(t, r.code == 3 && strings.Contains(r.out, "out.txt"), "finds what an earlier task built: %v", r)

	r = c.cli(t, "task", "--", `python3 -c 'x = bytearray(3 << 29); print("done")'`).ok(t)
	expect(t, r.out == "done\n" && strings.Contains(r.err, "out of RAM; starting it again with 2 GB"), "a task of 1.5 GB: %v", r)
	expect(t, get(c.cli(t, "usage", id).ok(t).last(), "memory.outOfMemory") == nil, "the sandbox itself had enough")

	c.cli(t, "task", "--", "sleep 4321 > /dev/null 2>&1 & echo started").ok(t)
	waitFor(t, 20*time.Second, time.Second, "a background process ends with its task", func() (bool, string) {
		r := c.cli(t, "exec", id, "pgrep -fx 'sleep 4321'")
		return r.code == 1, r.out
	})

	id, node := bucket()
	go func() { out <- c.cliT(t, 8*time.Minute, "task", "--", "echo begin; sleep 25; echo end") }()
	waitFor(t, time.Minute, time.Second, "the long task runs", func() (bool, string) {
		return c.cli(t, "exec", id, "pgrep -fx 'sleep 25'").code == 0, ""
	})
	c.newSandbox(t, "--type", "2c12g", "--node", node)
	r = <-out
	expect(t, r.code == 0 && r.out == "begin\nend\n" && strings.Contains(r.err, "starting it again"), "a task whose machine was needed: %v", r)
	after, on := bucket()
	expect(t, after != id && on != node, "it ran again in %s on %s, was in %s on %s", after, on, id, node)
}
