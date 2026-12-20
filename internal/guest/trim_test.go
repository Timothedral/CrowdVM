package guest

import (
	"os"
	"path/filepath"
	"strings"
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
