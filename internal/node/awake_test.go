package node

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Field test: a laptop node idle-suspended under its sandbox. While it hosts
// sandboxes the node holds a sleep inhibitor, and lets go when it hosts none.
func TestKeepAwakeWhileHosting(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("logind inhibitors are Linux only")
	}
	mark := filepath.Join(t.TempDir(), "held")
	// A fake systemd-inhibit: records its arguments while it runs.
	fakeAwakeTools(t, "#!/bin/sh\necho \"$@\" > "+mark+"\ntrap 'rm -f "+mark+"; exit 0' TERM\nwhile :; do sleep 0.05; done\n", "static")

	n := &Node{cfg: &Config{}, log: slog.New(slog.NewTextHandler(io.Discard, nil)), vms: map[string]*vmRec{}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { n.keepAwakeLoop(ctx); close(done) }()
	// The shell creates the file before it writes the arguments: held = written.
	held := func() bool { b, err := os.ReadFile(mark); return err == nil && len(b) > 0 }
	wait := func(what string, cond func() bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal(what)
			}
		}
	}
	time.Sleep(100 * time.Millisecond)
	if held() {
		t.Fatal("inhibitor held with no sandboxes")
	}
	n.mu.Lock()
	n.vms["bx_a"] = &vmRec{}
	n.mu.Unlock()
	wait("inhibitor not taken while hosting", held)
	if b, _ := os.ReadFile(mark); !strings.Contains(string(b), "--what=sleep") || !strings.Contains(string(b), "--mode=block") {
		t.Fatalf("inhibitor args: %s", b)
	}
	n.mu.Lock()
	delete(n.vms, "bx_a")
	n.mu.Unlock()
	// SIGKILL skips the trap: the process is gone, the mark stays. Check the
	// process instead by hosting again: a second inhibitor starts.
	_ = os.Remove(mark)
	time.Sleep(100 * time.Millisecond)
	n.mu.Lock()
	n.vms["bx_b"] = &vmRec{}
	n.mu.Unlock()
	wait("inhibitor not taken again", held)
	cancel()
	<-done
}

// fakeAwakeTools puts a fake systemd-inhibit (script) and a systemctl that
// reports sleep.target as state first in PATH, and shortens the tick.
func fakeAwakeTools(t *testing.T, script, state string) {
	t.Helper()
	bin := t.TempDir()
	for name, body := range map[string]string{"systemd-inhibit": script, "systemctl": "#!/bin/sh\necho " + state + "\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tick, retry := awakeTick, awakeRetry
	awakeTick, awakeRetry = 20*time.Millisecond, 30*time.Millisecond
	t.Cleanup(func() { awakeTick, awakeRetry = tick, retry })
}

// runKeepAwake starts the loop and returns a stop that waits for it to end.
// The stop also runs at cleanup, before fakeAwakeTools restores the timings.
func runKeepAwake(t *testing.T, n *Node) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { n.keepAwakeLoop(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

// waitFile waits until path has content.
func waitFile(t *testing.T, path, what string) []byte {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, _ := os.ReadFile(path); len(b) > 0 {
			return b
		}
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

// Issue #29: on a headless server polkit refuses the inhibitor to a service
// without a login session. The node says so once at INFO and keeps asking
// quietly, so it takes the inhibitor once allowed (a polkit rule, or the
// owner logging in on a laptop).
func TestKeepAwakeQuietWhenRefused(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("logind inhibitors are Linux only")
	}
	for _, refusal := range []string{
		"Failed to inhibit: Access denied as the requested operation requires interactive authentication.", // systemd 258+
		"Failed to inhibit: Interactive authentication required.",                                          // systemd 257
	} {
		dir := t.TempDir()
		calls, mark := filepath.Join(dir, "calls"), filepath.Join(dir, "held")
		// Refused three times, then granted.
		fakeAwakeTools(t, "#!/bin/sh\necho x >> "+calls+"\nif [ $(wc -l < "+calls+") -le 3 ]; then echo '"+refusal+"' >&2; exit 1; fi\n"+
			"echo held > "+mark+"\nwhile :; do sleep 0.05; done\n", "static")
		// A refusal must end within a tick (logind answers at once; 10s in production).
		awakeTick = 200 * time.Millisecond
		var logs bytes.Buffer
		n := &Node{cfg: &Config{}, log: slog.New(slog.NewTextHandler(&logs, nil)), vms: map[string]*vmRec{"bx_a": {}}}
		stop := runKeepAwake(t, n)
		waitFile(t, mark, "inhibitor not taken after the refusals")
		time.Sleep(2 * awakeTick) // a tick to announce it
		stop()
		out := logs.String()
		if strings.Count(out, "logind refuses") != 1 || strings.Contains(out, "level=WARN") ||
			strings.Count(out, "keeping the machine awake") != 1 ||
			strings.Index(out, "no sandboxes here") < strings.Index(out, "keeping the machine awake") {
			t.Fatalf("%s\nlogs:\n%s", refusal, out)
		}
	}
}

// An inhibitor killed from outside leaves nothing on stderr. The node still
// warns once and takes a new inhibitor after awakeRetry.
func TestKeepAwakeWarnsWhenKilled(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("logind inhibitors are Linux only")
	}
	mark := filepath.Join(t.TempDir(), "pid")
	fakeAwakeTools(t, "#!/bin/sh\necho $$ > "+mark+"\nwhile :; do sleep 0.05; done\n", "static")
	awakeTick = 100 * time.Millisecond
	var logs bytes.Buffer
	n := &Node{cfg: &Config{}, log: slog.New(slog.NewTextHandler(&logs, nil)), vms: map[string]*vmRec{"bx_a": {}}}
	stop := runKeepAwake(t, n)
	pid, err := strconv.Atoi(strings.TrimSpace(string(waitFile(t, mark, "inhibitor not taken"))))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * awakeTick) // a tick to announce it
	_ = os.Remove(mark)
	p, _ := os.FindProcess(pid)
	if err := p.Kill(); err != nil { // SIGKILL
		t.Fatal(err)
	}
	waitFile(t, mark, "inhibitor not taken again after it was killed")
	time.Sleep(2 * awakeTick)
	stop()
	out := logs.String()
	if strings.Count(out, "level=WARN") != 1 || strings.Count(out, "the sleep inhibitor ended") != 1 ||
		strings.Count(out, "keeping the machine awake") != 2 {
		t.Fatalf("logs:\n%s", out)
	}
}

// A machine with sleep.target masked cannot sleep: no inhibitor is needed.
func TestKeepAwakeSkipsMaskedSleep(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("logind inhibitors are Linux only")
	}
	calls := filepath.Join(t.TempDir(), "calls")
	fakeAwakeTools(t, "#!/bin/sh\necho x >> "+calls+"\nsleep 10\n", "masked")
	n := &Node{cfg: &Config{}, log: slog.New(slog.NewTextHandler(io.Discard, nil)), vms: map[string]*vmRec{"bx_a": {}}}
	done := make(chan struct{})
	go func() { n.keepAwakeLoop(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop runs although sleep.target is masked")
	}
	if _, err := os.Stat(calls); err == nil {
		t.Fatal("inhibitor started although sleep.target is masked")
	}
}

func TestKeepAwakeOff(t *testing.T) {
	c := Config{}
	if v, _ := c.Get("keep-awake"); v != "true" {
		t.Fatalf("default keep-awake = %s", v)
	}
	if err := c.Set("keep-awake", "false"); err != nil || !c.NoKeepAwake {
		t.Fatalf("set false: %v %v", err, c.NoKeepAwake)
	}
	if err := c.Set("keep-awake", ""); err != nil || c.NoKeepAwake {
		t.Fatalf("reset: %v %v", err, c.NoKeepAwake)
	}
}
