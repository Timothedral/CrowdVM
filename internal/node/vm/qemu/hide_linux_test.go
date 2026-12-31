package qemu

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func init() { // this test binary stands in for crowdvm-node
	if len(os.Args) > 1 && os.Args[1] == HideCommand {
		fmt.Fprintln(os.Stderr, ExecHidden(os.Args[2:]))
		os.Exit(1)
	}
}

// What it hides is unreadable for the command only, and the command keeps its
// pid, its other files and no extra rights, however it is started.
func TestHideDevices(t *testing.T) {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil { // as node.NoDumps does
		t.Fatal(err)
	}
	defer unix.Prctl(unix.PR_SET_DUMPABLE, 1, 0, 0, 0) //nolint:errcheck
	dir := t.TempDir()
	hidden, seen := filepath.Join(dir, "nvidia1"), filepath.Join(dir, "nvidia0")
	node, other := filepath.Join(dir, "dri", "renderD128"), filepath.Join(dir, "dri", "renderD129")
	if err := os.Mkdir(filepath.Dir(node), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{hidden, seen, node, other} {
		if err := os.WriteFile(p, []byte("open\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, start := range map[string]func(*exec.Cmd) error{
		"plain": (*exec.Cmd).Start, "idle": startIdle, "lower": func(c *exec.Cmd) error { return startLower(c, 1) },
	} {
		cmd := exec.Command("/bin/sh", "-c", `echo $$; cat "$1" "$2" 2>&1; grep CapEff /proc/self/status; cat "$3"; ls "${3%/*}"`, "sh", seen, hidden, node)
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		cmd.SysProcAttr = sysProcAttr()
		if err := startHiding(cmd, node, []string{hidden, filepath.Join(dir, "gone")}, start); errors.Is(err, unix.EPERM) {
			t.Skipf("no user namespaces here: %v", err)
		} else if err != nil {
			t.Fatal(err)
		}
		if v, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err != nil || v != 0 {
			t.Errorf("%s: still dumpable: %d %v", name, v, err)
		}
		err := cmd.Wait()
		s := out.String()
		if err != nil || !strings.HasPrefix(s, fmt.Sprintf("%d\nopen\n", cmd.Process.Pid)) || !strings.Contains(s, "ermission denied") || !strings.Contains(s, "CapEff:\t0000000000000000\nopen\nrenderD128\n") {
			t.Errorf("%s: %v, pid %d\n%s", name, err, cmd.Process.Pid, s)
		}
	}
	for _, p := range []string{hidden, other} {
		if b, err := os.ReadFile(p); err != nil || string(b) != "open\n" {
			t.Errorf("changed outside: %s %q %v", p, b, err)
		}
	}
}

func TestNvidiaExcept(t *testing.T) {
	all := []string{"/dev/nvidia0", "/dev/nvidia1", "/dev/nvidia10"}
	if got := nvidiaExcept("Model: \t RTX 3090\nDevice Minor: \t 1\nGPU Excluded:\t No\n", all); !reflect.DeepEqual(got, []string{"/dev/nvidia0", "/dev/nvidia10"}) {
		t.Errorf("%v", got)
	}
	if got := nvidiaExcept("", all); got != nil { // an AMD or Intel GPU
		t.Errorf("%v", got)
	}
}
