package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestHomeOverlay tries to break /home on the overlay root (image v4): file
// operations on what comes from the image, tools, containers, fork, stop and
// resume, and guests from before the change next to new ones. Needs the full
// image and the internet.
//
//	CROWDVM_E2E=1 CROWDVM_HOMETEST=files,tools,old   which parts
//	CROWDVM_HOMETEST_OLD=DIR   folder with a crowdvm-guest that keeps /home on
//	                           the encrypted partition (part old)
func TestHomeOverlay(t *testing.T) {
	parts := os.Getenv("CROWDVM_HOMETEST")
	if os.Getenv("CROWDVM_E2E") != "1" || parts == "" {
		t.Skip("set CROWDVM_E2E=1 CROWDVM_HOMETEST=files,tools,old")
	}
	killStale(t, runsRoot())
	watchdog(t)
	c := newBenchCluster(t, 0, "")
	c.runBenchNode(t, "0")
	for part, f := range map[string]func(*testing.T, *cluster){"files": homeFiles, "tools": homeTools, "old": homeOldGuest} {
		if strings.Contains(parts, part) {
			t.Run(part, func(t *testing.T) { f(t, c) })
		}
	}
}

// homeCheck runs testdata/home.sh in the sandbox and fails on a FAIL line.
func (c *cluster) homeCheck(t *testing.T, id, part string) {
	t.Helper()
	b, err := os.ReadFile("testdata/home.sh")
	must(t, err)
	r := c.cliT(t, 20*time.Minute, "exec", id, "--json=false", "--timeout", "0", "--", "bash", "-c", string(b), "home.sh", part)
	t.Logf("%s", r.out)
	if strings.Contains(r.out, "FAIL ") || !strings.HasSuffix(strings.TrimSpace(r.out), "done") {
		t.Errorf("home.sh %s failed: %s", part, r.err)
	}
}

// homeKept checks what homeFiles left in /home.
const homeKept = `set -e
[ "$(find ~/keep/cargo-moved | wc -l)" = "$(cat ~/keep/count)" ] # a renamed image folder
cargo --version && rustc --version
[ "$(stat -c %h ~/keep/link)" = 2 ] && cmp ~/keep/a ~/keep/b
[ -z "$(ls -A ~/keep/cargo-copy/bin)" ]
[ "$(ls -A ~/.rustup/toolchains/*/share)" = new ] # a replaced image folder
tail -1 ~/.profile | grep -q "home test"
[ -z "$(find ~ -xdev ! -user user -print -quit)" ]
python3 -c 'import sqlite3,os; assert sqlite3.connect(os.path.expanduser("~/keep/db")).execute("select count(*) from t").fetchone()[0]>=9999'
stat -f -c %T ~`

func (c *cluster) homeExpect(t *testing.T, id, fs, when string) {
	t.Helper()
	if r := c.execR(t, id, homeKept); r.code != 0 || !strings.HasSuffix(strings.TrimSpace(r.out), fs) {
		t.Errorf("%s: want /home intact on %s: %v", when, fs, r)
	} else {
		t.Logf("%s: /home intact on %s", when, fs)
	}
}

func homeFiles(t *testing.T, c *cluster) {
	id := c.newSandbox(t, "--type", "2c2g", "--name", "home-files") // the node has room for it and its fork
	c.homeCheck(t, id, "files")
	c.homeExpect(t, id, "overlayfs", "before")
	fr := c.cliT(t, 5*time.Minute, "fork", id, "--wait", "--name", "home-fork").ok(t) // a live snapshot
	fork := gets(fr.event("ready"), "id")
	c.homeExpect(t, fork, "overlayfs", "fork of the running sandbox")
	c.deleteSandbox(t, fork)
	c.stopResume(t, id)
	c.homeExpect(t, id, "overlayfs", "after stop and resume")
	old := os.Getenv("CROWDVM_HOMETEST_OLD")
	if old == "" {
		return
	}
	// The sandbox moves to a node that has not been updated yet, and back.
	c.guestFrom(t, old)
	c.stopResume(t, id)
	c.homeExpect(t, id, "ext2/ext3", "resumed by the old guest")
	c.sh(t, id, "echo old > ~/keep/by-old")
	c.guestFrom(t, "")
	c.stopResume(t, id)
	c.homeExpect(t, id, "ext2/ext3", "back on the new guest")
	c.sh(t, id, "grep -q old ~/keep/by-old")
}

func homeTools(t *testing.T, c *cluster) {
	id := c.newSandbox(t, "--type", "4c4g", "--name", "home-tools", "--no-snapshots")
	defer c.deleteSandbox(t, id)
	c.homeCheck(t, id, "tools")
}

// homeOldGuest: a sandbox made by the old guest keeps its /home on ext4.
func homeOldGuest(t *testing.T, c *cluster) {
	old := os.Getenv("CROWDVM_HOMETEST_OLD")
	if old == "" {
		t.Skip("set CROWDVM_HOMETEST_OLD")
	}
	c.guestFrom(t, old)
	id := c.newSandbox(t, "--type", "4c4g", "--name", "home-old")
	c.homeCheck(t, id, "files-old")
	c.homeExpect(t, id, "ext2/ext3", "made by the old guest")
	c.guestFrom(t, "")
	c.stopResume(t, id)
	c.homeExpect(t, id, "ext2/ext3", "resumed by the new guest")
}

func (c *cluster) stopResume(t *testing.T, id string) {
	t.Helper()
	c.cliT(t, 6*time.Minute, "stop", id, "--wait").ok(t)
	c.cliT(t, 6*time.Minute, "resume", id).ok(t)
}

// guestFrom makes the node boot sandboxes with dir's guest ("" = this
// checkout's).
func (c *cluster) guestFrom(t *testing.T, dir string) {
	t.Helper()
	ours, guest := filepath.Join(c.root, "guest.ours"), filepath.Join(c.bin, "crowdvm-guest")
	if _, err := os.Stat(ours); err != nil {
		must(t, os.Rename(guest, ours))
	}
	from := ours
	if dir != "" {
		from = filepath.Join(dir, "crowdvm-guest")
	}
	c.cmd(t, time.Minute, nil, "cp", "-f", "--remove-destination", from, guest)
	c.runBenchNode(t, "0")
}
