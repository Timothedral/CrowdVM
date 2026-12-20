package bench

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// A disk counts as saturated with writes for an interval when writes were in
// flight in at least saturatedPending of the samples and waited
// saturatedWaitMs on average: the writers waited for the disk all that time.
// What it wrote per second of pending writes is then what it sustains,
// whatever the benchmark wrote into its cache. Short bursts, even deep ones,
// leave writes pending only part of the time and do not count.
//
// The kernel counts discards (a trim) as writes in flight but not in the
// write totals, so an interval with discards pending more than
// maxDiscardShare of it is not judged.
const (
	saturatedPending = 0.9
	saturatedWaitMs  = 50
	maxDiscardShare  = 0.1
	watchSamples     = 60
	sustainedKeep    = 7 * 24 * time.Hour // a sustained rate counts this long after it was last reached
)

// diskCounters are a block device's write and discard totals from its sysfs
// stat file (sectors of 512 bytes, time in ms).
type diskCounters struct {
	writes, writeSectors, writeMs, discardMs uint64
}

// Watch follows the disk that holds dir for d from the kernel's counters
// (Linux; elsewhere it never reports), without writing anything. It returns
// the rate the disk wrote per second of pending writes if it was saturated
// with writes all that time.
func Watch(ctx context.Context, dir string, d time.Duration) (mbps float64, ok bool) {
	return watchDev(ctx, diskDev(dir), d)
}

// watchDev is Watch on the sysfs block device dir dev.
func watchDev(ctx context.Context, dev string, d time.Duration) (mbps float64, ok bool) {
	a, have := readCounters(dev)
	start := time.Now()
	t := time.NewTicker(d / watchSamples)
	defer t.Stop()
	pending := 0
	for range watchSamples {
		select {
		case <-ctx.Done():
			return 0, false
		case <-t.C:
		}
		if have && writesInFlight(dev) {
			pending++
		}
	}
	b, have2 := readCounters(dev)
	if !have || !have2 {
		return 0, false
	}
	return saturated(a, b, time.Since(start), float64(pending)/watchSamples)
}

// saturated judges an interval of length d from the counters at its start
// and end and the share of samples with writes in flight.
func saturated(a, b diskCounters, d time.Duration, pending float64) (mbps float64, ok bool) {
	if d <= 0 || b.writes <= a.writes || b.writeSectors < a.writeSectors || b.writeMs < a.writeMs || b.discardMs < a.discardMs { // idle, or the counters were reset
		return 0, false
	}
	wait := float64(b.writeMs-a.writeMs) / float64(b.writes-a.writes)
	discards := float64(b.discardMs-a.discardMs) / (d.Seconds() * 1000)
	if pending < saturatedPending || wait < saturatedWaitMs || discards > maxDiscardShare {
		return 0, false
	}
	return float64((b.writeSectors-a.writeSectors)*512) / (d.Seconds() * pending) / 1e6, true
}

// Sustain folds one interval of watching the disk into b and rescores it;
// it reports whether b changed. A saturated rate below what the disk is
// rated by lowers its rating until a week after the disk last fell that low.
func Sustain(b *proto.Benchmark, mbps float64, saturated bool, now time.Time) bool {
	d := &b.Disk
	changed := false
	if !d.SustainedAt.IsZero() && now.Sub(d.SustainedAt) > sustainedKeep {
		d.SustainedWriteMBps, d.SustainedAt, changed = 0, time.Time{}, true
	}
	if saturated && mbps < DiskMBps(*d) {
		d.SustainedWriteMBps, d.SustainedAt, changed = mbps, now, true
	}
	if changed {
		Score(b)
	}
	return changed
}

// readCounters reads the stat file of the sysfs block device dir dev.
func readCounters(dev string) (diskCounters, bool) {
	if dev == "" {
		return diskCounters{}, false
	}
	data, err := os.ReadFile(filepath.Join(dev, "stat"))
	if err != nil {
		return diskCounters{}, false
	}
	return parseStat(string(data))
}

// parseStat parses a sysfs block stat line (Documentation/block/stat.rst).
// Kernels before 4.18 have no discard fields; they count discards as writes.
func parseStat(data string) (diskCounters, bool) {
	f := strings.Fields(data)
	if len(f) < 8 {
		return diskCounters{}, false
	}
	var v [4]uint64
	for i, field := range []int{4, 6, 7, 14} {
		if field >= len(f) {
			break
		}
		n, err := strconv.ParseUint(f[field], 10, 64)
		if err != nil {
			return diskCounters{}, false
		}
		v[i] = n
	}
	return diskCounters{writes: v[0], writeSectors: v[1], writeMs: v[2], discardMs: v[3]}, true
}

// writesInFlight reports whether the device has writes in flight now.
func writesInFlight(dev string) bool {
	data, err := os.ReadFile(filepath.Join(dev, "inflight"))
	f := strings.Fields(string(data))
	return err == nil && len(f) == 2 && f[1] != "0"
}

// wholeDisk walks from a sysfs block device dir to the disk below it: from a
// partition to its disk, and through device-mapper devices on one device
// (LUKS, plain LVM). The disk's other partitions slow it as much.
func wholeDisk(dev string) string {
	for {
		if _, err := os.Stat(filepath.Join(dev, "partition")); err == nil {
			dev = filepath.Dir(dev)
			continue
		}
		below, _ := os.ReadDir(filepath.Join(dev, "slaves"))
		if len(below) != 1 {
			return dev
		}
		next, err := filepath.EvalSymlinks(filepath.Join(dev, "slaves", below[0].Name()))
		if err != nil {
			return dev
		}
		dev = next
	}
}

// mountSource returns the source (e.g. /dev/nvme0n1p2) of the mount that
// holds the absolute path dir, from /proc/self/mountinfo.
func mountSource(mountinfo, dir string) string {
	best, src := -1, ""
	for _, line := range strings.Split(mountinfo, "\n") {
		f := strings.Fields(line)
		sep := slices.Index(f, "-")
		if sep < 5 || len(f) < sep+3 {
			continue
		}
		mp := f[4]
		if (dir == mp || strings.HasPrefix(dir, strings.TrimSuffix(mp, "/")+"/")) && len(mp) >= best {
			best, src = len(mp), f[sep+2]
		}
	}
	return src
}
