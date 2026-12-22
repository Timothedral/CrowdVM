package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// testKeepWork: work done since the last save survives a node that breaks at
// the worst moment. No periodic save hides a loss here.
func testKeepWork(t *testing.T, c *cluster) {
	n := c.nodes[0]
	if c.sharedID != "" { // merged lanes: the node has room for two sandboxes, and the groups here need both
		c.cliT(t, 6*time.Minute, "stop", c.sharedID, "--wait").ok(t)
		t.Cleanup(func() { c.cliT(t, 6*time.Minute, "resume", c.sharedID) })
	}
	link := c.nodeLink(t)
	c.killNode(t, n)
	c.nodeCmd(t, n, 30*time.Second, "config", "set", "snapshot-interval", "off")
	c.nodeCmd(t, n, 30*time.Second, "config", "set", "server", link.url())
	c.startNode(t, n)
	t.Cleanup(func() { // groups of merged lanes may follow on this cluster
		link.cut(false)
		_ = n.proc.cmd.Process.Kill()
		<-n.proc.done
		c.nodeCmd(t, n, 30*time.Second, "config", "set", "snapshot-interval", "60s")
		c.nodeCmd(t, n, 30*time.Second, "config", "set", "server", c.url)
		c.startNode(t, n)
	})
	t.Run("away", func(t *testing.T) { c.nodeAwayForLong(t, n, link) })
	t.Run("boot-timeout", func(t *testing.T) { c.bootTimeoutWhileAway(t, n, link) })
	t.Run("stop-cut", func(t *testing.T) { c.stopCutAfterItsLayer(t, n, false) })
	t.Run("stop-cut-crashed", func(t *testing.T) { c.stopCutAfterItsLayer(t, n, true) })
}

// runNode starts n without waiting for it to be online.
func (c *cluster) runNode(t *testing.T, n *node) {
	n.proc = c.start(t, n.name, c.nodeBin(), "run", "--data-dir", n.dir)
}

// nodeAwayForLong: the link of a node is down for longer than the server waits
// for a node without work (3 minutes), and its machines work on. One sandbox is
// asked to start, to stop and to start again; the owner of the other gives its
// newer work up. (The node has room for two.)
func (c *cluster) nodeAwayForLong(t *testing.T, n *node, link *nodeLink) {
	num := func(id string) (k int) {
		_, _ = fmt.Sscan(c.sh(t, id, "tail -n1 ~/lines"), &k)
		return k
	}
	ids := map[string]string{}
	for _, name := range []string{"stop", "force"} {
		id := c.newSandbox(t, "--name", "keep-away-"+name, "--node", n.name)
		ids[name] = id
		c.sh(t, id, "echo 1 > ~/lines && sync")
		c.cliT(t, 5*time.Minute, "snapshot", id, "keep-away-"+name).ok(t)
		t.Cleanup(func() { c.cli(t, "snapshot", "rm", "keep-away-"+name) })
		c.sh(t, id, `sudo systemd-run -q --uid=$(id -u) sh -c "i=1; while sleep 1; do i=\$((i+1)); echo \$i >> $HOME/lines; sync; done"`)
	}
	time.Sleep(3 * time.Second)
	at := num(ids["stop"])
	expect(t, at > 1, "nothing is written")
	link.cut(true)
	cut := time.Now()
	waitFor(t, 2*time.Minute, time.Second, "the node counts as away", func() (bool, string) { return c.state(t, ids["stop"]) == "error", c.state(t, ids["stop"]) })
	r := c.cliT(t, time.Minute, "resume", ids["stop"], "--no-wait")
	t.Logf("resume: %v", r)
	expect(t, r.code != 0 && strings.Contains(r.out+r.err, "stop --force "+ids["stop"]), "the way out is not named: %v", r)
	r = c.cliT(t, time.Minute, "stop", ids["stop"])
	r.ok(t)
	t.Logf("stop: %v", r)
	time.Sleep(time.Until(cut.Add(3*time.Minute + 15*time.Second)))
	r = c.cliT(t, time.Minute, "resume", ids["stop"], "--no-wait")
	t.Logf("resume of the one that waits to stop: %v", r)
	expect(t, r.code == 0 && strings.Contains(r.out+r.err, "stop --force "+ids["stop"]), "the way out is not named: %v", r)

	c.cliT(t, 2*time.Minute, "stop", ids["force"], "--force", "--wait").ok(t)
	c.cliT(t, 5*time.Minute, "resume", ids["force"], "--node", c.nodes[1].name).ok(t)
	expect(t, num(ids["force"]) == 1, "the one that gave up its work does not start from its save")

	away := int(time.Since(cut).Seconds())
	link.cut(false)
	waitFor(t, 3*time.Minute, time.Second, "it works again", func() (bool, string) {
		st := c.state(t, ids["stop"])
		return st == "ready" || st == "idle" || st == "running", st
	})
	got := num(ids["stop"])
	t.Logf("line %d at the cut, %d s away, now line %d", at, away, got)
	expect(t, got > at+away*8/10, "went back to line %d", got)
	for _, id := range ids {
		c.deleteSandbox(t, id)
	}
}

// bootTimeoutWhileAway: the node's link is down, its daemon restarts and takes
// the running machine over, but the guest agent does not answer within the 3
// minutes of a boot. Once the link is back the sandbox is in error with its
// disk, and a resume goes on from it.
func (c *cluster) bootTimeoutWhileAway(t *testing.T, n *node, link *nodeLink) {
	id := c.newSandbox(t, "--name", "keep-timeout", "--node", n.name)
	c.sh(t, id, "echo saved > ~/work && sync")
	c.cliT(t, 5*time.Minute, "snapshot", id, "keep-timeout").ok(t)
	t.Cleanup(func() { c.cli(t, "snapshot", "rm", "keep-timeout") })
	c.sh(t, id, "echo newer > ~/work && sync && sudo systemd-run --on-active=2 --timer-property=AccuracySec=100ms systemctl mask --runtime --now crowdvm-guest")
	waitFor(t, 2*time.Minute, time.Second, "the guest agent is off", func() (bool, string) { h, _ := c.sandbox(t, id)["health"].(string); return h == "degraded", h })
	link.cut(true)
	must(t, n.proc.cmd.Process.Kill())
	<-n.proc.done
	c.runNode(t, n)
	waitFor(t, 5*time.Minute, time.Second, "the node gives up on the guest", func() (bool, string) {
		return strings.Contains(c.logTail(n.name, 1<<20), id+" boot timeout"), c.state(t, id)
	})
	sb := c.sandbox(t, id)
	expect(t, sb["state"] == "error" && sb["error"] == "node_offline", "while the node is away: %v %v", sb["state"], sb["error"])
	link.cut(false)
	waitFor(t, 2*time.Minute, time.Second, "the node is back and has told", func() (bool, string) {
		sb = c.sandbox(t, id)
		return sb["error"] != "node_offline" && sb["state"] != "provisioning" && sb["state"] != "provisioned", fmt.Sprint(sb["state"], " ", sb["error"])
	})
	t.Logf("after the return: %v, error %v", sb["state"], sb["error"])
	if sb["state"] == "error" {
		c.cliT(t, 5*time.Minute, "resume", id).ok(t)
	}
	got := strings.TrimSpace(c.sh(t, id, "cat ~/work"))
	expect(t, got == "newer", "the sandbox went back to its last save: %q", got)
	c.deleteSandbox(t, id)
}

// stopCutAfterItsLayer: the node dies in a stop after it recorded the disk as
// the stop's layer and before it removed the machine. The stop of a machine
// that runs saves its disk ahead; that of a crashed one has only this layer.
func (c *cluster) stopCutAfterItsLayer(t *testing.T, n *node, crashed bool) {
	id := c.newSandbox(t, "--name", "keep-stop", "--node", n.name)
	r := c.execR(t, id, "head -c 1024M /dev/urandom > ~/work && sync && sha256sum ~/work | cut -c1-64", "--timeout", "600")
	expect(t, r.code == 0, "write: %v", r)
	sum := strings.TrimSpace(r.out)

	dir := filepath.Join(n.dir, "vm", "vms", id)
	for i := range 100000 { // the folder goes last and slowly, so that the kill hits
		must(t, os.WriteFile(filepath.Join(dir, fmt.Sprint("pad", i)), nil, 0o644))
	}
	disk := func() string {
		var rec struct{ Disk string }
		b, _ := os.ReadFile(filepath.Join(dir, "vm.json"))
		_ = json.Unmarshal(b, &rec)
		return rec.Disk
	}
	recorded := func() bool { // the machine's own disk is a layer
		d := disk()
		if d == "" {
			return false
		}
		ls, _ := filepath.Glob(filepath.Join(n.dir, "vm", "snapshots", "*.json"))
		for _, l := range ls {
			if b, _ := os.ReadFile(l); bytes.Contains(b, []byte(d)) {
				return true
			}
		}
		return false
	}
	if crashed {
		pid := qemuPID(id)
		expect(t, pid > 0, "no machine to crash")
		_ = syscall.Kill(pid, syscall.SIGKILL)
		waitFor(t, time.Minute, time.Second, "the crash is noticed", func() (bool, string) { return c.state(t, id) == "error", c.state(t, id) })
	}
	expect(t, c.api(t, "POST", "/sandboxes/"+id+"/stop", map[string]any{}).status/100 == 2, "stop refused")
	waitFor(t, 3*time.Minute, 20*time.Millisecond, "the machine is off", func() (bool, string) { return qemuPID(id) == 0, "" })
	waitFor(t, time.Minute, 0, "the stop's layer is recorded", func() (bool, string) { return recorded(), disk() })
	_ = syscall.Kill(n.proc.cmd.Process.Pid, syscall.SIGKILL)
	<-n.proc.done
	expect(t, recorded(), "the node was done before the kill; nothing was tested")
	t.Logf("killed the node with %s recorded as a layer and still named by its machine", disk())
	c.startNode(t, n)

	if !eventually(t, 2*time.Minute, time.Second, "the stop ends", func() (bool, string) {
		return c.state(t, id) == "archived", fmt.Sprint(get(c.sandbox(t, id), "stop"))
	}) {
		c.cliT(t, 2*time.Minute, "stop", id, "--force", "--wait").ok(t)
	}
	if r := c.cliT(t, 5*time.Minute, "resume", id); r.code != 0 {
		t.Fatalf("the work is gone: %v", r)
	}
	got := strings.TrimSpace(c.sh(t, id, "sha256sum ~/work | cut -c1-64"))
	expect(t, got == sum, "the work is gone: sha256 %q, want %s", got, sum)
	c.deleteSandbox(t, id)
}
