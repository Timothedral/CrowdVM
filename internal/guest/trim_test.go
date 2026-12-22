package guest

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// startTrim runs a trim that lasts until killed and returns its result.
func startTrim(t *testing.T, tr *trimmer) <-chan error {
	t.Helper()
	tr.argv = []string{"sleep", "60"}
	res := make(chan error, 1)
	go func() { res <- tr.run() }()
	for i := 0; ; i++ {
		tr.mu.Lock()
		running := tr.proc != nil
		tr.mu.Unlock()
		if running {
			return res
		}
		if i > 500 {
			t.Fatal("trim did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitTrimEnd(t *testing.T, res <-chan error) {
	t.Helper()
	select {
	case err := <-res:
		if err != nil {
			t.Fatalf("killed trim reported %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hold did not stop the running trim")
	}
}

func trimHeld(tr *trimmer) bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.held
}

func TestTrimmerHold(t *testing.T) {
	var tr trimmer
	res := startTrim(t, &tr)
	tr.hold()
	waitTrimEnd(t, res)

	mark := filepath.Join(t.TempDir(), "trimmed")
	tr.argv = []string{"touch", mark}
	if err := tr.run(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("trim ran while held")
	}
	tr.release()
	if err := tr.run(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mark); err != nil {
		t.Fatal("trim did not run after release")
	}

	tr.argv = []string{"sh", "-c", "echo no discard support >&2; exit 1"}
	if err := tr.run(); err == nil || !strings.Contains(err.Error(), "no discard support") {
		t.Fatalf("failed trim: %v", err)
	}
}

// prepare-stop and freeze stop a periodic trim (they trim or snapshot the
// disk next); thaw lets it run again.
func TestPrepareStopAndFreezeHoldTrim(t *testing.T) {
	for _, path := range []string{"/v1/internal/prepare-stop", "/v1/internal/freeze"} {
		e := newEnv(t, proto.GuestConfig{})
		res := startTrim(t, &e.a.trim)
		e.mustOK("POST", path, map[string]any{"force": true})
		waitTrimEnd(t, res)
		if !trimHeld(&e.a.trim) {
			t.Fatalf("%s did not hold the trim", path)
		}
		e.mustOK("POST", "/v1/internal/thaw", nil)
		if trimHeld(&e.a.trim) {
			t.Fatalf("thaw after %s did not release the trim", path)
		}
	}
}

// The node gave up on a stop while the guest prepared it (its drive filled up):
// the machine runs on, neither frozen nor marked as stopped.
func TestPrepareStopWithoutACallerIsUndone(t *testing.T) {
	e := newEnv(t, proto.GuestConfig{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := httptest.NewRecorder()
	e.a.handlePrepareStop(w, httptest.NewRequestWithContext(ctx, "POST", "/v1/internal/prepare-stop", nil))
	if !strings.Contains(w.Body.String(), "guest.thawed") || trimHeld(&e.a.trim) || e.a.unmarkCleanShutdown() {
		t.Fatalf("not undone: trim held %v, %s", trimHeld(&e.a.trim), w.Body)
	}
}

func TestTrimDelaySpread(t *testing.T) {
	lo, hi := trimEvery, time.Duration(0)
	for range 1000 {
		d := trimDelay()
		if d < trimEvery/2 || d >= trimEvery*3/2 {
			t.Fatalf("delay %v out of range", d)
		}
		lo, hi = min(lo, d), max(hi, d)
	}
	if lo > trimEvery*2/3 || hi < trimEvery*4/3 {
		t.Fatalf("delays %v..%v are not spread", lo, hi)
	}
}

// Space freed inside goes back to the host soon, not up to 90 minutes later;
// less than trimFreed waits for the hourly trim.
func TestTrimAfterFreeing(t *testing.T) {
	defer func(tick, settle time.Duration) { trimTick, trimSettle = tick, settle }(trimTick, trimSettle)
	trimTick, trimSettle = 5*time.Millisecond, 20*time.Millisecond
	dir := t.TempDir()
	var used atomic.Int64
	used.Store(30 << 30)
	tr := trimmer{used: used.Load, argv: []string{"mktemp", filepath.Join(dir, "XXXXXX")}}
	trims := func() int { ents, _ := os.ReadDir(dir); return len(ents) }
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { tr.loop(&Agent{}, stop); close(done) }()
	defer func() { close(stop); <-done }()

	time.Sleep(50 * time.Millisecond)
	used.Add(-trimFreed / 2)
	time.Sleep(100 * time.Millisecond)
	if n := trims(); n != 0 {
		t.Fatalf("%d trims after 0.5 GiB was freed", n)
	}
	used.Add(4 << 30) // new data does not make up for what was freed
	time.Sleep(50 * time.Millisecond)
	used.Add(-trimFreed / 2)
	for end := time.Now().Add(5 * time.Second); trims() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no trim after 1 GiB was freed")
		}
	}
	time.Sleep(100 * time.Millisecond)
	if n := trims(); n != 1 {
		t.Fatalf("%d trims for 1 GiB freed, want 1", n)
	}
}

// With little room on the node less is enough, and the trim still waits until
// ext4 let go of the blocks.
func TestTrimWithLittleRoom(t *testing.T) {
	defer func(d time.Duration) { trimSettle = d }(trimSettle)
	trimSettle = 30 * time.Millisecond
	mark := filepath.Join(t.TempDir(), "trimmed")
	used := int64(30 << 30)
	tr := trimmer{used: func() int64 { return used }, argv: []string{"touch", mark}}
	a := &Agent{}
	trimmed := func() bool { _, err := os.Stat(mark); return err == nil }
	tr.look(a, true)
	used -= 100 << 20
	tr.look(a, true)
	if trimmed() {
		t.Fatal("trimmed before ext4 let go of the blocks")
	}
	time.Sleep(trimSettle)
	tr.look(a, false)
	if trimmed() {
		t.Fatal("trimmed for 100 MiB with plenty of room")
	}
	tr.look(a, true)
	time.Sleep(trimSettle)
	tr.look(a, true)
	if !trimmed() {
		t.Fatal("not trimmed for 100 MiB with little room")
	}
}
