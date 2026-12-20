package bench

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/crowdvm/crowdvm/internal/proto"
)

const (
	diskBlock = 4 << 20
	syncBlock = 64 << 10        // one random read or write of the latency test
	syncPairs = 8               // writers, and as many readers beside them
	syncTime  = 2 * time.Second // the latency test stops after this at the latest
)

// Disk reports free space in dir and sequential throughput: write total bytes
// in 4 MiB blocks + fsync, then read them back bypassing the page cache
// (posix_fadvise DONTNEED on Linux, FILE_FLAG_NO_BUFFERING on Windows).
// Then it measures what a sandbox's flushes wait for: random 64 KiB writes
// into that file, each followed by a flush (fdatasync), next to as many
// random reads, at most total/8 bytes written.
func Disk(ctx context.Context, dir string, total int64) (proto.DiskBench, error) {
	r := proto.DiskBench{Path: dir}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return r, err
	}
	free, err := diskFree(dir)
	if err != nil {
		return r, err
	}
	r.FreeGiB = float64(free) / (1 << 30)
	// Never use more than 1/4 of the free space.
	total = min(total, int64(free/4)/diskBlock*diskBlock)
	if total < diskBlock {
		return r, fmt.Errorf("not enough free space for the disk test")
	}

	f, err := os.CreateTemp(dir, ".crowdvm-bench-*")
	if err != nil {
		return r, err
	}
	path := f.Name()
	defer os.Remove(path)
	defer f.Close()

	buf := aligned(diskBlock)
	_, _ = rand.Read(buf) // incompressible
	start := time.Now()
	var n int64
	for n < total && ctx.Err() == nil {
		w, err := f.Write(buf)
		n += int64(w)
		if err != nil {
			return r, err
		}
	}
	if err := f.Sync(); err != nil {
		return r, err
	}
	r.WriteMBps = float64(n) / time.Since(start).Seconds() / 1e6

	rf, err := openUncached(path)
	if err != nil {
		return r, err
	}
	defer rf.Close()
	start = time.Now()
	var rn int64
	for ctx.Err() == nil {
		m, err := rf.Read(buf)
		rn += int64(m)
		if err == io.EOF {
			break
		}
		if err != nil {
			return r, err
		}
	}
	r.ReadMBps = float64(rn) / time.Since(start).Seconds() / 1e6

	lf, err := openUncached(path) // without what the read-back cached
	if err != nil {
		return r, err
	}
	defer lf.Close()
	lat, err := syncWrites(ctx, f, lf, n/syncBlock, int(n/8/syncBlock))
	if err != nil {
		return r, err
	}
	if len(lat) > 0 {
		r.SyncWriteP50Ms = ms(lat[len(lat)/2])
		r.SyncWriteP99Ms = ms(lat[len(lat)*99/100])
	}
	return r, nil
}

// syncWrites writes ops random blocks of the file's first blocks, each
// followed by a flush, while as many readers read random blocks through rf,
// and returns the write latencies sorted.
func syncWrites(ctx context.Context, f, rf *os.File, blocks int64, ops int) ([]time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, syncTime)
	defer cancel()
	var (
		left             atomic.Int64
		mu               sync.Mutex
		lat              []time.Duration
		firstErr         error
		writers, readers sync.WaitGroup
	)
	left.Store(int64(ops))
	fail := func(err error) {
		mu.Lock()
		firstErr = cmp.Or(firstErr, err)
		mu.Unlock()
		cancel()
	}
	for range syncPairs {
		writers.Go(func() {
			buf := aligned(syncBlock)
			_, _ = rand.Read(buf)
			var mine []time.Duration
			for ctx.Err() == nil && left.Add(-1) >= 0 {
				start := time.Now()
				_, err := f.WriteAt(buf, mrand.Int64N(blocks)*syncBlock)
				if err == nil {
					err = datasync(f)
				}
				if err != nil {
					fail(err)
					break
				}
				mine = append(mine, time.Since(start))
			}
			mu.Lock()
			lat = append(lat, mine...)
			mu.Unlock()
		})
		readers.Go(func() {
			buf := aligned(syncBlock)
			for ctx.Err() == nil {
				if _, err := rf.ReadAt(buf, mrand.Int64N(blocks)*syncBlock); err != nil {
					fail(err)
				}
			}
		})
	}
	writers.Wait()
	cancel()
	readers.Wait()
	slices.Sort(lat)
	return lat, firstErr
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// aligned returns a buffer of size bytes aligned to 4 KiB (needed for
// unbuffered I/O on Windows).
func aligned(size int) []byte {
	b := make([]byte, size+4096)
	off := int(4096 - uintptr(unsafe.Pointer(&b[0]))&4095)
	if off == 4096 {
		off = 0
	}
	return b[off : off+size]
}

// DataDirFree is a helper for capacity defaults.
func DataDirFree(dir string) (uint64, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	return diskFree(filepath.Clean(dir))
}
