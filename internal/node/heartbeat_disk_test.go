//go:build linux || darwin

package node

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// Issue 26: while the host disk stalled, heartbeats waited on it and the
// server dropped the node. Building the heartbeat must not wait for disk
// I/O, nor for a lock that is held across it.

// heartbeatWithin fails t when building a heartbeat takes longer than d.
func heartbeatWithin(t *testing.T, n *Node, d time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() { n.heartbeatPayload(true); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("the heartbeat waited %v for the disk", d)
	}
}

// stall makes path a FIFO: opening it blocks, like I/O on a stalled disk,
// until the test ends (or release opens the other end).
func stall(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if f, err := os.OpenFile(path, os.O_RDWR, 0); err == nil {
			f.Close()
		}
	})
}

func TestHeartbeatDoesNotWaitForFileIO(t *testing.T) {
	cases := []struct {
		name, file string
		op         func(n *Node)
	}{
		{"vms.json on destroy", "vms.json.tmp", func(n *Node) { _ = n.DestroyVM(context.Background(), "bx_1") }},
		{"warm.json on create", "warm.json", func(n *Node) { _, _ = n.CreateVM(spec("bx_2")) }},
		{"config.json on set", "config.json", func(n *Node) { _, _ = n.SetConfig("cpus", "4") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n := diskTestNode(t)
			n.vms["bx_1"] = &vmRec{id: "bx_1", spec: spec("bx_1"), status: proto.VMStatus{SandboxID: "bx_1", State: proto.VMRunning}}
			n.heartbeatPayload(true) // measures the disk once, before the stall
			opDone := make(chan struct{})
			t.Cleanup(func() { <-opDone }) // runs after stall's cleanup lets op finish
			stall(t, filepath.Join(n.cfg.DataDir, c.file))
			go func() { c.op(n); close(opDone) }()
			time.Sleep(200 * time.Millisecond) // op is stuck on the file now
			heartbeatWithin(t, n, 3*time.Second)
		})
	}
}

func TestHeartbeatDoesNotWalkTheDataDir(t *testing.T) {
	n := diskTestNode(t)
	entered, block := make(chan struct{}, 1), make(chan struct{})
	old := dirSize
	dirSize = func(string) int64 { entered <- struct{}{}; <-block; return 0 }
	var once sync.Once
	unblock := func() { once.Do(func() { close(block) }) }
	t.Cleanup(func() {
		unblock()
		dirSize = old
	})
	n.disk, n.diskAt = DiskState{LimitBytes: 100 << 30, HeadroomBytes: 50 << 30}, time.Now().Add(-time.Minute)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { n.roomLoop(ctx); close(done) }()
	t.Cleanup(func() { unblock(); cancel(); <-done })
	select {
	case <-entered: // measured in the background
	case <-time.After(3 * time.Second):
		t.Fatal("a stale disk value was not refreshed")
	}
	heartbeatWithin(t, n, 3*time.Second)
	unblock()
	waitFor(t, "refreshed", func() bool {
		n.diskMu.Lock()
		defer n.diskMu.Unlock()
		return time.Since(n.diskAt) < diskStateTTL
	})
}

// blockDataDirFree makes the free-space call block until the test ends.
func blockDataDirFree(t *testing.T) {
	t.Helper()
	old, block := dataDirFree, make(chan struct{})
	dataDirFree = func(string) (uint64, error) { <-block; return 0, nil }
	t.Cleanup(func() {
		close(block)
		dataDirFree = old
	})
}

func TestHeartbeatDoesNotStatTheDataDirWithDiskUnset(t *testing.T) {
	n := diskTestNode(t)
	n.cfg.DiskGiB = 0 // default: free space decides
	n.disk, n.diskAt = DiskState{LimitBytes: 100 << 30, HeadroomBytes: 50 << 30}, time.Now()
	blockDataDirFree(t)
	heartbeatWithin(t, n, 3*time.Second)
}

// The warm loop must not stat the data dir under n.mu, nor deadlock on it
// when the disk is nearly full (capacity then takes n.mu for Usage).
func TestWarmLoopKeepsNodeResponsiveOnFullDisk(t *testing.T) {
	n := diskTestNode(t)
	n.cfg.DiskGiB, n.cfg.Paused, n.cfg.WarmPool = 0, false, 1
	n.warmShape = &proto.VMSpec{ImageID: "img", Size: proto.Size{VCPU: 1, MemoryMiB: 512, DiskGiB: 1}}
	n.disk, n.diskAt = DiskState{LimitBytes: 100 << 30}, time.Now().Add(time.Hour) // full, never refreshed
	blockDataDirFree(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go n.warmLoop(ctx)
	time.Sleep(3 * warmTick)
	done := make(chan struct{})
	go func() { n.Usage(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the warm loop held n.mu for 3s")
	}
}
