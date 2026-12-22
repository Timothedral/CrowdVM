package node

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/bench"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// A benchmark stored by an older build has no flush latency: the node
// measures the disk again when it starts and rates it like new ones,
// keeping the rest and what the disk sustained in use (issue 24).
func TestRemeasureDiskOfStoredBenchmark(t *testing.T) {
	h := start(t, nil)
	h.stop()
	seen := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	old := proto.Benchmark{RanAt: time.Now(), CPU: proto.CPUBench{MultiScore: 40000}, Memory: proto.MemoryBench{TotalMiB: 64 << 10},
		Disk:           proto.DiskBench{FreeGiB: 900, WriteMBps: 1526, SustainedWriteMBps: 40, SustainedAt: seen},
		Network:        proto.NetworkBench{Via: "lan", DownMbps: 1000, UpMbps: 1000},
		Virtualization: proto.VirtInfo{Accel: "kvm"}, Categories: map[string]string{"disk": "high"}}
	if err := SaveBenchmark(h.cfg.DataDir, old); err != nil {
		t.Fatal(err)
	}
	h.node = New(h.cfg, h.drv, h.log)
	h.run(t)
	waitFor(t, "disk measured again", func() bool {
		b, err := LoadBenchmark(h.cfg.DataDir)
		return err == nil && b.Disk.SyncWriteP99Ms > 0 && !h.node.benching.Load()
	})
	stored, err := LoadBenchmark(h.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []proto.Benchmark{h.node.Info().Bench, stored} {
		d := b.Disk
		if d.WriteMBps == 1526 || d.SustainedWriteMBps != 40 || !d.SustainedAt.Equal(seen) || bench.DiskMBps(d) > 40 {
			t.Fatalf("disk: %+v", d)
		}
		if b.CPU.MultiScore != 40000 || b.Categories["cpu"] != "high" {
			t.Fatalf("rescored: %v", b.Categories)
		}
		rated := b
		bench.Score(&rated)
		if rated.Score != b.Score {
			t.Fatalf("score %d, want %d", b.Score, rated.Score)
		}
	}
	// A quick run writes into an empty cache again: what the disk sustained
	// still holds. A full run starts afresh (the data dir may be on a new disk).
	b, err := h.node.RunBenchmark(context.Background(), true)
	if err != nil || b.Disk.SustainedWriteMBps != 40 || bench.DiskMBps(b.Disk) > 40 {
		t.Fatalf("quick rerun: %v %+v", err, b.Disk)
	}
	b, err = h.node.RunBenchmark(context.Background(), false)
	if err != nil || b.Disk.SustainedWriteMBps != 0 || !b.Disk.SustainedAt.IsZero() {
		t.Fatalf("full rerun: %v %+v", err, b.Disk)
	}
}

// A node stopped during its disk test leaves the test file: the next start
// erases it and nothing else.
func TestStartErasesUnfinishedDiskTest(t *testing.T) {
	dir := t.TempDir()
	left, kept := filepath.Join(dir, ".crowdvm-bench-123"), filepath.Join(dir, "benchmark.json")
	for _, p := range []string{left, kept} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removePartFiles(dir)
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatalf("the test file is still there: %v", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatal(err)
	}
}
