package qemu

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestHTTPDriverWorks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	// It lists the driver and opens the URL, but cannot read: like on Windows.
	bad := filepath.Join(t.TempDir(), "qemu-img")
	os.WriteFile(bad, []byte("#!/bin/sh\n[ \"$1\" = --help ] && echo 'Supported formats: http copy-on-read' && exit 0\nexit 1\n"), 0o755)
	if detectLazy(bad) {
		t.Error("a qemu-img that cannot read over HTTP passes")
	}
	qimg, err := exec.LookPath("qemu-img")
	if err != nil {
		t.Skip("no qemu-img")
	}
	out, _ := exec.Command(qimg, "info", "http://127.0.0.1:1/").CombinedOutput()
	if missing := strings.Contains(string(out), "Unknown "); detectLazy(qimg) == missing {
		t.Errorf("%s: driver missing %v, passes %v: %s", qimg, missing, !missing, out)
	}
}
