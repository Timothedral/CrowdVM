package node

import (
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/vm"
	"github.com/crowdvm/crowdvm/internal/proto"
)

type adoptStore struct{ vm.Store }

func (adoptStore) Snapshots() []proto.SnapshotRef {
	return []proto.SnapshotRef{
		{ID: "snap_1", SandboxID: "bx_saved", CreatedAt: time.Now().Add(-9 * time.Hour)},
		{ID: "snap_2", SandboxID: "bx_saved", CreatedAt: time.Now().Add(-5 * time.Hour)},
	}
}

type adoptDriver struct{ sweepDriver }

func (*adoptDriver) List() []proto.VMStatus {
	at := time.Now().Add(-30 * time.Hour)
	return []proto.VMStatus{{SandboxID: "bx_saved", StartedAt: at, State: proto.VMStopped}, {SandboxID: "bx_never", StartedAt: at, State: proto.VMStopped}}
}

// A daemon that restarts every day must not put the daily copy off for ever.
func TestSnapshotTimerSurvivesRestart(t *testing.T) {
	n := New(&Config{DataDir: t.TempDir()}, &adoptDriver{sweepDriver{store: adoptStore{}}}, nil)
	n.adoptVMs()
	for id, want := range map[string]time.Duration{"bx_saved": 5 * time.Hour, "bx_never": 30 * time.Hour} {
		if got := time.Since(n.vms[id].lastSnap).Round(time.Hour); got != want {
			t.Errorf("%s: last saved %s ago, want %s", id, got, want)
		}
	}
}
