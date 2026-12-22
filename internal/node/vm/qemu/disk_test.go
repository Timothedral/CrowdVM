//go:build linux

package qemu

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeProbeQEMU fails like qemu when its arguments contain one of fails.
func fakeProbeQEMU(t *testing.T, fails ...string) string {
	t.Helper()
	s := "#!/bin/sh\ncase \"$*\" in\n"
	for _, f := range fails {
		s += fmt.Sprintf("*%q*) echo \"qemu: %s not available\" >&2; exit 1;;\n", f, f)
	}
	s += "esac\nread cmd\n[ \"$cmd\" = quit ]\n"
	p := filepath.Join(t.TempDir(), "qemu")
	if err := os.WriteFile(p, []byte(s), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestPickDiskMode: cache=none with the first AIO mode qemu accepts in the
// data dir, qemu's defaults when O_DIRECT does not work there, and an
// error for a setting that does not work.
func TestPickDiskMode(t *testing.T) {
	cases := []struct {
		fails      []string
		seccomp    bool
		cache, aio string
		want       diskMode
		err        bool
	}{
		{want: diskMode{"none", "io_uring"}},
		{fails: []string{"aio=io_uring"}, want: diskMode{"none", "native"}},
		{fails: []string{"aio=io_uring", "aio=native"}, want: diskMode{"none", "threads"}},
		{fails: []string{"cache=none"}, want: diskMode{}},                            // no O_DIRECT: as before
		{fails: []string{"-sandbox on"}, seccomp: true, want: diskMode{}},            // probed under the seccomp filter
		{cache: "writeback", aio: "threads", want: diskMode{"writeback", "threads"}}, // owner's choice
		{cache: "writeback", fails: []string{"aio=io_uring", "aio=native"}, want: diskMode{"writeback", "threads"}},
		{aio: "io_uring", fails: []string{"aio=io_uring"}, err: true},
		{cache: "none", fails: []string{"cache=none"}, err: true},
	}
	for i, c := range cases {
		dir := t.TempDir()
		os.Mkdir(filepath.Join(dir, "disks"), 0o755)
		var logs []string
		d := &Driver{qemu: fakeProbeQEMU(t, c.fails...), seccomp: c.seccomp,
			opt: Options{DataDir: dir, Logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }}}
		got, err := d.pickDiskMode(c.cache, c.aio)
		if (err != nil) != c.err || got != c.want {
			t.Errorf("case %d: got %+v, %v; want %+v (error %v)", i, got, err, c.want, c.err)
		}
		// The log names the mode in use, and why each better one is not.
		last := fmt.Sprintf("use cache=%s aio=%s", c.want.cache, c.want.aio)
		if c.want == (diskMode{}) {
			last = "page cache"
		}
		if !c.err && !strings.Contains(logs[len(logs)-1], last) {
			t.Errorf("case %d: mode not logged: %q", i, logs)
		}
		if c.want.aio == "native" && (len(logs) != 2 || !strings.Contains(logs[0], "aio=io_uring not available")) {
			t.Errorf("case %d: fallback reason not logged: %q", i, logs)
		}
		if ents, _ := os.ReadDir(filepath.Join(dir, "disks")); len(ents) != 0 {
			t.Errorf("case %d: probe files left: %v", i, ents)
		}
	}
}

// TestPickIOThread: no iothread with the QEMU versions that can count an
// idle one as I/O wait, which makes an idle node look disk-stalled.
func TestPickIOThread(t *testing.T) {
	for v, want := range map[string]bool{
		"QEMU emulator version 8.2.2 (Debian 1:8.2.2+ds-0ubuntu1.10)":  true,
		"QEMU emulator version 10.1.3":                                 true,
		"QEMU emulator version 10.2.0 (qemu-10.2.0-1.fc44)":            false,
		"QEMU emulator version 10.2.1 (Debian 1:10.2.1+ds-1ubuntu3.4)": false,
		"QEMU emulator version 11.0.5":                                 false,
		"QEMU emulator version 11.1.3":                                 false,
		"QEMU emulator version 11.1.4 (Debian 1:11.1.4+ds-1~bpo13+2)":  false, // fixed upstream, not with liburing 2.9
		"QEMU emulator version 11.2.0-dirty":                           false,
		"custom build":                                                 true, // unknown
	} {
		bin := filepath.Join(t.TempDir(), "qemu")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n[ \"$1\" = --version ] && echo '"+v+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		logged := false
		d := &Driver{qemu: bin, opt: Options{Logf: func(string, ...any) { logged = true }}}
		if got := d.pickIOThread(); got != want || logged == want {
			t.Errorf("%s: iothread %v (logged %v), want %v", v, got, logged, want)
		}
	}
}

// TestPickDiskModeQEMU runs the probe on the installed qemu.
func TestPickDiskModeQEMU(t *testing.T) {
	bin, err := exec.LookPath("qemu-system-x86_64")
	if err != nil {
		t.Skip("qemu-system-x86_64 not installed")
	}
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "disks"), 0o755)
	out, _ := exec.Command(bin, "-help").Output()
	d := &Driver{qemu: bin, seccomp: strings.Contains(string(out), "\n-sandbox "), opt: Options{DataDir: dir, Logf: t.Logf}}
	m, err := d.pickDiskMode("", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("disk mode in %s: %+v", dir, m)
	if _, err := d.pickDiskMode("", "bogus"); err == nil {
		t.Fatal("aio=bogus accepted")
	}
}
