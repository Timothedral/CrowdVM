package guest

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// trimmer runs fstrim while the sandbox runs, so space the guest frees goes
// back to the host before the stop, not only in prepare-stop: within a
// minute once trimFreed was freed, and about once an hour for the rest. The
// images mask fstrim.timer; the agent does it instead, which also covers
// images built before this. prepare-stop and freeze hold it (a running trim is
// killed), thaw releases it.
type trimmer struct {
	mu   sync.Mutex
	held bool
	proc *os.Process   // the running trim
	done chan struct{} // closed when proc has exited
	argv []string      // test knob; default ionice -c3 fstrim -a
	used func() int64  // test knob; default the bytes used on the disk
}

const (
	trimEvery = time.Hour
	trimFreed = 1 << 30
)

var trimTick = 30 * time.Second

// trimDelay is half to one and a half trimEvery, so the sandboxes of a
// node (started together after a node restart) do not trim at once.
func trimDelay() time.Duration { return trimEvery/2 + rand.N(trimEvery) }

func (t *trimmer) loop(a *Agent, stop <-chan struct{}) {
	used := t.used
	if used == nil {
		used = func() int64 { u, _ := diskUsage(a.diskRoot()); return u }
	}
	tick := time.NewTicker(trimTick)
	defer tick.Stop()
	last, freed, due := used(), int64(0), time.Now().Add(trimDelay())
	for {
		select {
		case <-stop:
			t.hold()
			return
		case <-tick.C:
		}
		// Between two ticks new files hide what was deleted: the hourly trim
		// gets that. ext4 skips the block groups where nothing was freed.
		now := used()
		freed += max(0, last-now)
		last = now
		if freed < trimFreed && time.Now().Before(due) {
			continue
		}
		freed, due = 0, time.Now().Add(trimDelay())
		if err := t.run(); err != nil {
			a.log.Printf("periodic fstrim: %v", err)
		}
	}
}

// run trims once unless held or already running.
func (t *trimmer) run() error {
	t.mu.Lock()
	if t.held || t.proc != nil {
		t.mu.Unlock()
		return nil
	}
	argv := t.argv
	if argv == nil {
		argv = []string{"fstrim", "-a"}
		if _, err := exec.LookPath("ionice"); err == nil {
			argv = append([]string{"ionice", "-c3"}, argv...) // idle I/O class
		}
	}
	var out bytes.Buffer
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.mu.Unlock()
		return err
	}
	done := make(chan struct{})
	t.proc, t.done = cmd.Process, done
	t.mu.Unlock()
	err := cmd.Wait()
	close(done)
	t.mu.Lock()
	killed := t.held
	t.proc, t.done = nil, nil
	t.mu.Unlock()
	if err != nil && !killed {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(lastLines(out.String(), 3)))
	}
	return nil
}

// hold kills a running trim, waits for it to end, and keeps new ones out
// until release.
func (t *trimmer) hold() {
	t.mu.Lock()
	t.held = true
	p, done := t.proc, t.done
	t.mu.Unlock()
	if p == nil {
		return
	}
	_ = p.Kill()
	select {
	case <-done:
	case <-time.After(10 * time.Second): // ext4 stops a killed FITRIM between block groups
	}
}

func (t *trimmer) release() {
	t.mu.Lock()
	t.held = false
	t.mu.Unlock()
}
