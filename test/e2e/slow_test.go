package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// slow (opt-in, waits for the node's one-minute readings): a sandbox whose
// busy vCPUs all get one core of the host says so in the API and in
// `crowdvm info`, and stops saying it once it is idle.
func testSlow(t *testing.T, c *cluster) {
	if os.Getenv("CROWDVM_E2E_SLOW") != "1" {
		t.Skip("set CROWDVM_E2E_SLOW=1")
	}
	id := c.newSandbox(t, "--type", "small", "--no-snapshots")
	defer c.deleteSandbox(t, id)
	slow := func() string { return gets(c.sandbox(t, id), "slow") }
	t.Logf("before: slow %q", slow())
	c.sh(t, id, `for i in $(seq $(nproc)); do setsid nohup sh -c 'while :; do :; done' >/dev/null 2>&1 & done`)
	if out, err := exec.Command("taskset", "-a", "-c", "-p", "0", strconv.Itoa(qemuPID(id))).CombinedOutput(); err != nil {
		t.Fatalf("taskset: %v %s", err, out)
	}
	t0 := time.Now()
	waitFor(t, 3*time.Minute, 5*time.Second, "slow names the CPU", func() (bool, string) { s := slow(); return strings.Contains(s, "its CPUs run at"), s })
	t.Logf("held back: after %s: %s", time.Since(t0).Round(time.Second), slow())
	expectContains(t, c.cli(t, "info", id).ok(t).out, "its CPUs run at", "crowdvm info")
	c.sh(t, id, `pkill -f '[w]hile :' || true`)
	waitFor(t, 3*time.Minute, 5*time.Second, "slow is gone", func() (bool, string) { s := slow(); return s == "", s })
	files, _ := filepath.Glob(filepath.Join(c.root, "*", "pressure.tsv"))
	for _, f := range files {
		b, _ := os.ReadFile(f)
		t.Logf("%s:\n%s", f, b)
	}
	expect(t, len(files) > 0, "no pressure.tsv under %s", c.root)
}
