package node

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/vm"
)

type sweepStore struct {
	vm.Store
	swept chan struct{}
}

func (s *sweepStore) SweepOrphans() {
	select {
	case s.swept <- struct{}{}:
	default:
	}
}

type sweepDriver struct {
	vm.Driver
	store vm.Store
}

func (d *sweepDriver) Store() vm.Store { return d.store }

func TestOrphanSweepRunsWithSnapshotsDisabled(t *testing.T) {
	old := orphanSweepInterval
	orphanSweepInterval = 5 * time.Millisecond
	defer func() { orphanSweepInterval = old }()
	st := &sweepStore{swept: make(chan struct{}, 10)}
	n := New(&Config{SnapshotInterval: "off"}, &sweepDriver{store: st}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { n.snapshotLoop(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	// More than one sweep verifies this is a recurring timer.
	for range 2 {
		select {
		case <-st.swept:
		case <-time.After(time.Second):
			t.Fatal("orphan sweep did not run while snapshots were disabled")
		}
	}
}

// The node erases the images the server says nothing needs, no other, and tells
// the server that it does not have them any more.
func TestImageSweep(t *testing.T) {
	old := orphanSweepInterval
	orphanSweepInterval = 20 * time.Millisecond
	t.Cleanup(func() { orphanSweepInterval = old }) // after the node stopped
	h := start(t, nil)
	for _, id := range []string{"os-v1", "os-v2", "mine"} {
		f := filepath.Join(t.TempDir(), id)
		if err := os.WriteFile(f, []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := h.drv.Store().ImportImage(id, f); err != nil {
			t.Fatal(err)
		}
	}
	h.node.markInfoDirty()
	images := func() (l []string) {
		h.srv.mu.Lock()
		defer h.srv.mu.Unlock()
		for _, b := range h.srv.beats {
			if b.Info != nil {
				l = slices.Sorted(slices.Values(b.Info.Images))
			}
		}
		return l
	}
	waitFor(t, "three images reported", func() bool { return len(images()) == 3 })
	h.srv.mu.Lock()
	h.srv.unneeded = []string{"os-v1", "elsewhere"}
	h.srv.mu.Unlock()
	waitFor(t, "os-v1 gone", func() bool { return slices.Equal(images(), []string{"mine", "os-v2"}) })
}
