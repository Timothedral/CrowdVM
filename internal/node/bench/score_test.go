package bench

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

func TestScore(t *testing.T) {
	low := proto.Benchmark{CPU: proto.CPUBench{MultiScore: 3000}, Memory: proto.MemoryBench{TotalMiB: 4096},
		Disk: proto.DiskBench{WriteMBps: 100, FreeGiB: 20}, Virtualization: proto.VirtInfo{Accel: "tcg"}}
	Score(&low)
	if low.Tier != "bronze" || low.Categories["gpu"] != "none" || low.Categories["network"] != "none" || low.Categories["cpu"] != "low" {
		t.Fatalf("low: %+v", low)
	}
	hi := proto.Benchmark{CPU: proto.CPUBench{MultiScore: 100000}, Memory: proto.MemoryBench{TotalMiB: 256 << 10},
		Disk: proto.DiskBench{WriteMBps: 6000, FreeGiB: 2000}, Network: proto.NetworkBench{DownMbps: 9000, UpMbps: 9000},
		GPUs: []proto.GPUInfo{{VRAMMiB: 49152}}, Virtualization: proto.VirtInfo{Accel: "kvm"}}
	Score(&hi)
	if hi.Tier != "platinum" || hi.Score < 900 {
		t.Fatalf("hi: %+v", hi)
	}
	for _, c := range hi.Categories {
		if c != "extreme" {
			t.Fatalf("hi categories %v", hi.Categories)
		}
	}
	// Same machine without acceleration is capped at bronze.
	hi.Virtualization.Accel = "none"
	Score(&hi)
	if hi.Tier != "bronze" {
		t.Fatalf("no accel tier %s", hi.Tier)
	}
}

// Issue 24: a DRAM-less QLC drive wrote 1,526 MB/s into its SLC cache and
// was rated "high", then sustained 25 to 73 MB/s under sandbox load.
func TestScoreDisk(t *testing.T) {
	node := func(d proto.DiskBench) proto.Benchmark {
		d.FreeGiB = 900
		b := proto.Benchmark{CPU: proto.CPUBench{MultiScore: 40000}, Memory: proto.MemoryBench{TotalMiB: 64 << 10},
			Disk: d, Network: proto.NetworkBench{DownMbps: 1000, UpMbps: 1000}, Virtualization: proto.VirtInfo{Accel: "kvm"}}
		Score(&b)
		return b
	}
	old := node(proto.DiskBench{WriteMBps: 2500}) // stored by an older build: rated as before
	if old.Categories["disk"] != "high" {
		t.Fatalf("old result: %v", old.Categories)
	}
	// A healthy drive's flushes do not change its rating: old and new
	// results compare as before.
	if fast := node(proto.DiskBench{WriteMBps: 2500, SyncWriteP50Ms: 1.9, SyncWriteP99Ms: 6.7}); fast.Score != old.Score || fast.Categories["disk"] != "high" {
		t.Fatalf("fast drive: %d %v, old %d", fast.Score, fast.Categories, old.Score)
	}
	// p99 of 11 to 14 ms was measured on a healthy NVMe in a machine in use.
	if busy := node(proto.DiskBench{WriteMBps: 2300, SyncWriteP99Ms: 13.9}); busy.Score != node(proto.DiskBench{WriteMBps: 2300}).Score {
		t.Fatalf("healthy drive in a busy machine: %d", busy.Score)
	}
	if ext := node(proto.DiskBench{WriteMBps: 5000, SyncWriteP99Ms: 13}); ext.Categories["disk"] != "extreme" {
		t.Fatalf("fast drive: %v", ext.Categories)
	}
	stall := node(proto.DiskBench{WriteMBps: 1526, SyncWriteP99Ms: 250})
	if stall.Categories["disk"] != "low" || stall.Score >= old.Score {
		t.Fatalf("stalling flushes: %d %v", stall.Score, stall.Categories)
	}
	full := node(proto.DiskBench{WriteMBps: 1526, SyncWriteP99Ms: 6, SustainedWriteMBps: 25, SustainedAt: time.Now()})
	if full.Categories["disk"] != "low" || full.Score >= old.Score {
		t.Fatalf("saturated in use: %d %v", full.Score, full.Categories)
	}
}

func TestSaturated(t *testing.T) {
	a := diskCounters{writes: 100, writeSectors: 1000, writeMs: 100}
	// A cache-full QLC drive: one minute, 3,000 writes of 512 KiB at 300 ms,
	// writes in flight all the time: 25 MB/s.
	full := diskCounters{writes: 100 + 3000, writeSectors: 1000 + 3000*1024, writeMs: 100 + 3000*300}
	if mbps, ok := saturated(a, full, time.Minute, 1); !ok || mbps < 25 || mbps > 27 {
		t.Fatalf("saturated: %v %v", mbps, ok)
	}
	// Writes pending 90 % of the minute: what it wrote per second of them.
	if mbps, ok := saturated(a, full, time.Minute, 0.9); !ok || mbps < 29 || mbps > 30 {
		t.Fatalf("pending 90 %%: %v %v", mbps, ok)
	}
	// A fast drive with deep queues: as slow per write, but it still writes
	// 2.5 GB/s, which is what it is rated by.
	deep := diskCounters{writes: 100 + 300_000, writeSectors: 1000 + 300_000*1024, writeMs: 100 + 300_000*50}
	if mbps, ok := saturated(a, deep, time.Minute, 1); !ok || mbps < 2500 {
		t.Fatalf("deep queues: %v %v", mbps, ok)
	}
	// The 870 EVO's minute of fsynced bursts below, with a trim holding
	// writes in flight 95 % of it: the kernel counts the discards as writes
	// in flight, not in the write totals.
	burstA := diskCounters{writes: 15921, writeSectors: 23779440, writeMs: 901762}
	burstB := diskCounters{writes: 17457, writeSectors: 36069176, writeMs: 1418380}
	if _, ok := saturated(burstA, burstB, time.Minute, 0.95); !ok {
		t.Fatal("bursts with writes pending 95 % without the discard counters")
	}
	trimB := burstB
	trimB.discardMs = 58_000
	if _, ok := saturated(burstA, trimB, time.Minute, 0.95); ok {
		t.Fatal("trim: saturated")
	}
	// Few discards do not stop the issue's case.
	fullTrim := full
	fullTrim.discardMs = 3_000
	if _, ok := saturated(a, fullTrim, time.Minute, 1); !ok {
		t.Fatal("full with a few discards: not saturated")
	}
	for name, c := range map[string]struct {
		a, b    diskCounters
		pending float64
	}{
		"idle":        {a, a, 1},
		"quick":       {a, diskCounters{writes: 3100, writeSectors: 1000 + 3000*1024, writeMs: 100 + 3000*2}, 1},
		"not pending": {a, full, 0.8},
		"reset":       {full, a, 1},
		// A Samsung 870 EVO (488 MB/s) for a minute: two random readers and
		// twelve fsynced 500 MB writes of 1.07 s each. Busy 96 % of the time
		// and writes waited 336 ms, but writes were in flight only 13 s.
		"bursts": {burstA, burstB, 13.0 / 60},
	} {
		if _, ok := saturated(c.a, c.b, time.Minute, c.pending); ok {
			t.Errorf("%s: saturated", name)
		}
	}
}

func TestWatch(t *testing.T) {
	// A fake sysfs block device dir: writes always in flight, but the
	// counters do not move.
	dev := t.TempDir()
	if _, ok := readCounters(dev); ok {
		t.Fatal("counters without a stat file")
	}
	if writesInFlight(dev) {
		t.Fatal("in flight without an inflight file")
	}
	os.WriteFile(filepath.Join(dev, "stat"), []byte("1 0 8 1 100 0 1000 100 3 50 60 0 0 0 0 0 0\n"), 0o644)
	for inflight, want := range map[string]bool{"0 3\n": true, "       3        0\n": false, "0 0\n": false} {
		os.WriteFile(filepath.Join(dev, "inflight"), []byte(inflight), 0o644)
		if got := writesInFlight(dev); got != want {
			t.Errorf("inflight %q: %v", inflight, got)
		}
	}
	if c, ok := readCounters(dev); !ok || c != (diskCounters{writes: 100, writeSectors: 1000, writeMs: 100}) {
		t.Fatalf("counters: %+v %v", c, ok)
	}
	if _, ok := watchDev(context.Background(), dev, 60*time.Millisecond); ok {
		t.Fatal("no writes: saturated")
	}
	if _, ok := Watch(context.Background(), t.TempDir(), 60*time.Millisecond); ok {
		t.Fatal("an idle disk is not saturated")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := watchDev(ctx, dev, time.Hour); ok {
		t.Fatal("cancelled")
	}
}

func TestSustain(t *testing.T) {
	b := proto.Benchmark{Disk: proto.DiskBench{WriteMBps: 1526, SyncWriteP99Ms: 6, FreeGiB: 900}, Virtualization: proto.VirtInfo{Accel: "kvm"}}
	Score(&b)
	now := time.Now()
	if Sustain(&b, 0, false, now) || b.Categories["disk"] != "high" {
		t.Fatalf("nothing seen: %v", b.Disk)
	}
	if Sustain(&b, 2600, true, now) || b.Disk.SustainedWriteMBps != 0 {
		t.Fatalf("saturated faster than rated: %v", b.Disk)
	}
	if !Sustain(&b, 73, true, now) || b.Categories["disk"] != "low" || b.Disk.SustainedWriteMBps != 73 {
		t.Fatalf("saturated at 73 MB/s: %v %v", b.Disk, b.Categories)
	}
	if Sustain(&b, 200, true, now.Add(time.Hour)) || b.Disk.SustainedWriteMBps != 73 {
		t.Fatalf("a faster saturated minute does not undo the lowest: %v", b.Disk)
	}
	if !Sustain(&b, 25, true, now.Add(2*time.Hour)) || b.Disk.SustainedWriteMBps != 25 {
		t.Fatalf("lower: %v", b.Disk)
	}
	if Sustain(&b, 0, false, now.Add(2*time.Hour+sustainedKeep)) {
		t.Fatal("kept for a week")
	}
	if !Sustain(&b, 0, false, now.Add(2*time.Hour+sustainedKeep+time.Minute)) || b.Disk.SustainedWriteMBps != 0 || !b.Disk.SustainedAt.IsZero() || b.Categories["disk"] != "high" {
		t.Fatalf("expired: %v %v", b.Disk, b.Categories)
	}
	// Still saturated, but less so, when the week runs out: the new rate
	// replaces the old one at once.
	Sustain(&b, 25, true, now)
	later := now.Add(sustainedKeep + time.Hour)
	if !Sustain(&b, 60, true, later) || b.Disk.SustainedWriteMBps != 60 || !b.Disk.SustainedAt.Equal(later) || b.Categories["disk"] != "low" {
		t.Fatalf("saturated when it expires: %v %v", b.Disk, b.Categories)
	}
}

func TestParseStat(t *testing.T) {
	const stat = ` 7055256    53246 832015422  3902479 30761625    58754 2073865403 63421876        0  3006097 67638381   304027        0 1215564976   145325   691737   168699
`
	c, ok := parseStat(stat)
	if want := (diskCounters{writes: 30761625, writeSectors: 2073865403, writeMs: 63421876, discardMs: 145325}); !ok || c != want {
		t.Fatalf("stat: %+v %v", c, ok)
	}
	// Before Linux 4.18: no discard fields.
	if c, ok := parseStat("1 2 3 4 5 6 7 8 0 9 10"); !ok || c != (diskCounters{writes: 5, writeSectors: 7, writeMs: 8}) {
		t.Fatalf("old stat: %+v %v", c, ok)
	}
	if _, ok := parseStat(""); ok {
		t.Fatal("empty")
	}
}

func TestWholeDisk(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	disk, part := filepath.Join(root, "nvme0n1"), filepath.Join(root, "nvme0n1", "nvme0n1p2")
	for _, d := range []string{filepath.Join(disk, "slaves"), part, filepath.Join(root, "dm-0", "slaves"), filepath.Join(root, "dm-1", "slaves")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(part, "partition"), []byte("2\n"), 0o644)
	os.Symlink(part, filepath.Join(root, "dm-0", "slaves", "nvme0n1p2")) // LUKS on a partition
	os.Symlink(part, filepath.Join(root, "dm-1", "slaves", "a"))         // spans two devices
	os.Symlink(disk, filepath.Join(root, "dm-1", "slaves", "b"))
	for dev, want := range map[string]string{disk: disk, part: disk, filepath.Join(root, "dm-0"): disk, filepath.Join(root, "dm-1"): filepath.Join(root, "dm-1")} {
		if got := wholeDisk(dev); got != want {
			t.Errorf("%s: %s, want %s", dev, got, want)
		}
	}
}

func TestDiskDev(t *testing.T) {
	dev := diskDev("/")
	if dev == "" {
		t.Skip("no block device under /")
	}
	t.Log(dev)
	if _, ok := readCounters(dev); !ok {
		t.Fatalf("%s: no counters", dev)
	}
	if _, err := os.Stat(filepath.Join(dev, "partition")); err == nil {
		t.Fatalf("%s is a partition", dev)
	}
}

func TestMountSource(t *testing.T) {
	const mi = `42 1 0:35 /@ / rw,noatime shared:1 - btrfs /dev/nvme0n1p2 rw,subvol=/@
60 42 0:35 /@home /home rw,noatime shared:158 - btrfs /dev/nvme0n1p2 rw,subvol=/@home
74 42 0:56 / /tmp rw,noatime shared:168 - tmpfs tmpfs rw
224 42 8:17 / /mnt/data rw,noatime shared:188 - ext4 /dev/sdb1 rw
225 42 8:33 / /mnt/data2 rw,noatime - ext4 /dev/sdc1 rw
`
	for dir, want := range map[string]string{
		"/var/lib/crowdvm": "/dev/nvme0n1p2", "/home/me/crowdvm": "/dev/nvme0n1p2", "/mnt/data": "/dev/sdb1",
		"/mnt/data/crowdvm": "/dev/sdb1", "/mnt/data2/x": "/dev/sdc1", "/tmp/x": "tmpfs",
	} {
		if got := mountSource(mi, dir); got != want {
			t.Errorf("%s: %q, want %q", dir, got, want)
		}
	}
}
