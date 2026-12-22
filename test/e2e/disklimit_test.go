package e2e

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// testDiskLimit: a sandbox writes until its node reaches the disk limit. It
// gets "No space left on device" there, the other sandbox works on, deleting
// makes room without a restart, and a stop and a resume at the limit keep
// every file.
func testDiskLimit(t *testing.T, c *cluster) {
	n := c.nodes[0]
	if c.sharedID != "" { // merged lanes: the node has room for two sandboxes
		c.cliT(t, 6*time.Minute, "stop", c.sharedID, "--wait").ok(t)
		t.Cleanup(func() { c.cliT(t, 6*time.Minute, "resume", c.sharedID) })
	}
	c.killNode(t, n)
	c.nodeCmd(t, n, 30*time.Second, "config", "set", "snapshot-interval", "off") // a save keeps deleted data until layers are merged
	c.startNode(t, n)
	t.Cleanup(func() {
		_ = n.proc.cmd.Process.Kill()
		<-n.proc.done
		c.nodeCmd(t, n, 30*time.Second, "config", "set", "snapshot-interval", "60s")
		c.startNode(t, n)
	})
	used := func() (gib int) {
		var out struct {
			Nodes []struct {
				ID    string      `json:"id"`
				Usage proto.Usage `json:"usage"`
			} `json:"nodes"`
		}
		c.apiJSON(t, "GET", "/nodes", nil, &out)
		for _, x := range out.Nodes {
			if x.ID == n.id {
				gib = x.Usage.DiskUsedGiB
			}
		}
		return gib
	}
	num := func(id, script string) int {
		v, err := strconv.Atoi(strings.TrimSpace(c.sh(t, id, script)))
		must(t, err)
		return v
	}
	avail := func(id string) int { return num(id, "df --output=avail -BM ~ | tail -1 | tr -d ' M'") }
	fills := c.newSandbox(t, "--name", "limit-fills", "--node", n.name)
	works := c.newSandbox(t, "--name", "limit-works", "--node", n.name)
	c.sh(t, works, `nohup sh -c 'i=0; while sleep 0.2; do i=$((i+1)); head -c 100k /dev/urandom > ~/w.$((i%20)) && sync ~/w.$((i%20)) && echo $i >> ~/written || echo $i >> ~/failed; done' >/dev/null 2>&1 & sleep 0.1`)
	c.sh(t, fills, "mkdir ~/keep && for i in $(seq 20); do head -c 5M /dev/urandom > ~/keep/$i; done; cd ~/keep && sha256sum * > ~/sums && sync")

	limit := used() + 8
	c.nodeCmd(t, n, 30*time.Second, "config", "set", "disk", strconv.Itoa(limit)+"G")
	t.Cleanup(func() { c.nodeCmd(t, n, 30*time.Second, "config", "set", "disk", "80G") })
	waitFor(t, time.Minute, time.Second, "df shows what the node has left", func() (bool, string) {
		a := avail(fills)
		return a < 5<<10, strconv.Itoa(a) + " MiB"
	})
	t.Logf("limit %d GiB: %d MiB free in the one, %d MiB in the other", limit, avail(fills), avail(works))

	r := c.execR(t, fills, `mkdir ~/fill; no=0; for i in $(seq 200); do
  dd if=/dev/urandom of=$HOME/fill/$i bs=1M count=100 conv=fsync 2>>/dev/shm/dd || { no=$((no+1)); sleep 3; }
  [ $no = 5 ] && break; done; grep -c "No space left on device" /dev/shm/dd; grep -c "Input/output error" /dev/shm/dd; du -sm ~/fill | cut -f1`, "--timeout", "300")
	f := strings.Fields(r.out)
	if len(f) != 3 || f[0] != "5" || f[1] != "0" {
		t.Fatalf("filling it: %v", r)
	}
	time.Sleep(3 * time.Second)
	t.Logf("full after %s MiB: the node uses %d of %d GiB, %d MiB free in the one, %d MiB in the other", f[2], used(), limit, avail(fills), avail(works))
	expect(t, used() <= limit, "the node uses %d of %d GiB", used(), limit)
	// Up to 64 MiB: what the guest lends a command that found no room to start.
	expect(t, avail(fills) <= 64 && avail(works) > 64, "free: %d MiB in the one that fills the node, %d MiB in the other", avail(fills), avail(works))
	before := num(works, "wc -l < ~/written")
	time.Sleep(3 * time.Second)
	expect(t, num(works, "wc -l < ~/written") > before && num(works, "cat ~/failed 2>/dev/null | wc -l") == 0, "the other sandbox could not write")

	// Room again, without a restart: in the sandbox at once, even what a save
	// still holds; on the node after a trim.
	c.cliT(t, 5*time.Minute, "snapshot", fills, "limit-save").ok(t)
	time.Sleep(12 * time.Second) // what the server shows is up to 10 s old
	usedBefore := used()
	c.sh(t, fills, "cd ~/fill && rm $(ls | head -13) && sync && sleep 10 && dd if=/dev/urandom of=$HOME/again bs=1M count=1200 conv=fsync")
	waitFor(t, time.Minute, time.Second, "it wrote where it had deleted", func() (bool, string) { return used() > usedBefore, strconv.Itoa(used()) })
	c.sh(t, fills, "rm ~/again && sync")
	waitFor(t, time.Minute, time.Second, "the node has the space back", func() (bool, string) { return used() == usedBefore, strconv.Itoa(used()) })
	c.cli(t, "snapshot", "rm", "limit-save").ok(t)

	// Full once more, now by root, who must not get past the limit either.
	c.execR(t, fills, `no=0; for i in $(seq 100); do sudo dd if=/dev/urandom of=/var/tmp/r$i bs=1M count=200 conv=fsync 2>/dev/null || { no=$((no+1)); sleep 3; }
  [ $no = 5 ] && break; done; sync`, "--timeout", "300")
	t.Logf("filled by root: the node uses %d of %d GiB", used(), limit)
	expect(t, used() <= limit, "root: the node uses %d of %d GiB", used(), limit)

	c.cliT(t, 5*time.Minute, "stop", fills, "--wait").ok(t)
	c.cliT(t, 5*time.Minute, "resume", fills, "--node", n.name).ok(t)
	c.sh(t, fills, "cd ~/keep && sha256sum --quiet -c ~/sums && [ $(ls ~/fill | wc -l) -gt 20 ]")
	expect(t, num(works, "cat ~/failed 2>/dev/null | wc -l") == 0, "the other sandbox could not write")
	t.Logf("resumed at the limit: the node uses %d of %d GiB", used(), limit)
}
