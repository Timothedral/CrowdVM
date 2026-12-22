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
// minute once trimFreed was freed, and about once an hour for the rest; sooner
// and for less while the node has little room (room.go). The images mask
// fstrim.timer; the agent does it instead, which also covers images built
// before this. prepare-stop and freeze hold it (a running trim is killed),
// thaw releases it.
type trimmer struct {
	mu   sync.Mutex
	held bool
	proc *os.Process   // the running trim
	done chan struct{} // closed when proc has exited
	argv []string      // test knob; default ionice -c3 fstrim -a
	used func() int64  // test knob; default the bytes used on the disk

	lookMu      sync.Mutex // one look at a time; guards the rest
	last, freed int64      // bytes used at the last look; freed since the last trim
	enough      time.Time  // when freed was first found to be enough
	at, due     time.Time  // the last trim; the next one whatever was freed
}

const (
	trimEvery = time.Hour
	trimFreed = 1 << 30
)

var (
	trimTick = 30 * time.Second
	// trimSettle: ext4 lets go of deleted blocks with its next commit, 5 s
	// later at most. A trim before that would miss them.
	trimSettle = 6 * time.Second
)

// trimDelay is half to one and a half trimEvery, so the sandboxes of a
// node (started together after a node restart) do not trim at once.
func trimDelay() time.Duration { return trimEvery/2 + rand.N(trimEvery) }

func (t *trimmer) loop(a *Agent, stop <-chan struct{}) {
	tick := time.NewTicker(trimTick)
	defer tick.Stop()
	for {
		t.look(a, false)
		select {
		case <-stop:
			t.hold()
			return
		case <-tick.C:
		}
	}
}

// look trims if enough was freed or it is time. tight: the node has little room.
func (t *trimmer) look(a *Agent, tight bool) {
	if !t.lookMu.TryLock() {
		return
	}
	defer t.lookMu.Unlock()
	start := time.Now()
	if t.due.IsZero() {
		t.at, t.due = start, start.Add(trimDelay())
	}
	used := t.used
	if used == nil {
		used = func() int64 { u, _ := diskUsage(a.diskRoot()); return u }
	}
	// Between two looks new files hide what was deleted: the hourly trim
	// gets that. ext4 skips the block groups where nothing was freed.
	now := used()
	t.freed += max(0, t.last-now)
	t.last = now
	enough, due := int64(trimFreed), t.due
	if tight {
		enough, due = trimFreed/16, t.at.Add(trimEvery/12)
	}
	if t.freed < enough {
		t.enough = time.Time{}
	} else if t.enough.IsZero() {
		t.enough = start
	}
	if (t.enough.IsZero() || start.Sub(t.enough) < trimSettle) && start.Before(due) {
		return
	}
	t.freed, t.enough, t.at, t.due = 0, time.Time{}, start, start.Add(trimDelay())
	if err := t.run(); err != nil {
		a.log.Printf("periodic fstrim: %v", err)
	}
}

func (t *trimmer) isHeld() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.held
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
