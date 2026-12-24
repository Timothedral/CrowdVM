package guest

import (
	"bytes"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// A copy with a larger disk than its source writes next to nothing to grow:
// no inode tables, and a copy that gets its own key re-encrypts the source's
// size only. Needs root and loop devices (in a sandbox: sudo CROWDVM_E2E=1).
func TestOpenDataGrowsCheaply(t *testing.T) {
	if os.Getenv("CROWDVM_E2E") != "1" || os.Geteuid() != 0 {
		t.Skip("set CROWDVM_E2E=1 and run as root in a sandbox")
	}
	sh := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	img := filepath.Join(t.TempDir(), "disk")
	sh("truncate", "-s", "600M", img)
	if err := run([]byte("label: gpt\nname="+dataPartName+", type="+dataPartType+"\n"), "sfdisk", img); err != nil {
		t.Fatal(err)
	}
	disk := sh("losetup", "-f", "-P", "--show", img)
	defer exec.Command("losetup", "-d", disk).Run()
	written := func() int64 { // MiB
		b, _ := os.ReadFile("/sys/block/" + filepath.Base(disk) + "/stat")
		n, _ := strconv.ParseInt(strings.Fields(string(b))[6], 10, 64)
		return n >> 11
	}
	shut := func() {
		_ = unix.Unmount(dataMount, 0)
		_ = run(nil, "cryptsetup", "close", dataPartName)
	}
	defer shut()
	part := disk + "p1"
	source, own := bytes.Repeat([]byte{1}, 64), bytes.Repeat([]byte{2}, 64)
	for _, s := range []struct {
		what, size string
		key, old   []byte
		most       int64
	}{
		{"first boot", "", source, nil, 100},
		{"copy with its own key", "10G", own, source, 900},
		{"copy of that", "20G", own, nil, 30},
		{"the same, not grown", "", own, nil, 10},
	} {
		if s.size != "" {
			sh("truncate", "-s", s.size, img)
			sh("losetup", "-c", disk)
		}
		before := written()
		if err := openData(disk, part, s.key, s.old, log.New(io.Discard, "", 0)); err != nil {
			t.Fatalf("%s: %v", s.what, err)
		}
		if n := written() - before; n > s.most {
			t.Errorf("%s: wrote %d MiB, want at most %d", s.what, n, s.most)
		} else {
			t.Logf("%s: wrote %d MiB", s.what, n)
		}
		if m := sh("findmnt", "-n", "-o", "OPTIONS", dataMount); !strings.Contains(m, "noinit_itable") {
			t.Errorf("%s: mounted with %s", s.what, m)
		}
		var st unix.Statfs_t
		if err := unix.Statfs(dataMount, &st); err != nil {
			t.Fatal(err)
		}
		if gib := int64(st.Blocks) * int64(st.Bsize) >> 30; s.size != "" && strconv.FormatInt(gib+1, 10)+"G" != s.size {
			t.Errorf("%s: %d GiB on a disk of %s", s.what, gib, s.size)
		}
		f := filepath.Join(dataMount, "f")
		if s.what == "first boot" {
			if err := os.WriteFile(f, []byte("work"), 0o600); err != nil {
				t.Fatal(err)
			}
		} else if b, _ := os.ReadFile(f); string(b) != "work" {
			t.Errorf("%s: the file holds %q", s.what, b)
		}
		shut()
	}
	if opens(part, source) {
		t.Error("the source's key still opens the copy")
	}
}
