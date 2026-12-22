package qemu

import (
	"context"
	"runtime"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// A drive that runs full must not reach the guests: a failed write turns their
// root file system read-only. The node therefore pauses its own VMs before the
// drive is full. Everything derives from the free space the owner wants kept
// (SetKeepFree, setting disk-reserve):
//
//	free < 1/2  a VM is paused once it wrote 1/16 of that line since the drive
//	            crossed it, so those that write little work on
//	free < 1/4  a VM is paused as soon as it writes at all
//	free > 3/4  paused VMs go on, by themselves (never below ioErrorFree)
//
// Should the drive run full all the same (a download of the owner), QEMU pauses
// the VM at the failed write and repeats that write when it goes on.

// diskPoll is how often a VM and the drive are looked at; five times as often
// once the reserve is touched. 10 GiB are kept free by default, so 5 GiB lie
// between the first line and a full drive: 25 looks at 1 GB/s.
var diskPoll = time.Second

// ioErrorFree is the least free space with which a paused VM goes on.
var ioErrorFree uint64 = 2 << 30

// badWrites is how many repeats of a write may fail with room on the drive
// before that is called a defect of the drive (proto.PausedDiskError).
const badWrites = 5

// werror is the -drive option for failed writes. QEMU pauses a VM on ENOSPC by
// itself; on Windows a full drive arrives as another error, so there every
// failed write pauses. On Linux other errors stay the guest's, as on a PC.
func werror(goos string) string {
	if goos == "windows" {
		return ",werror=stop"
	}
	return ""
}

var werrorArg = werror(runtime.GOOS) // replaced in tests

func (d *Driver) keepFree() uint64 {
	d.mu.Lock()
	fn := d.keep
	d.mu.Unlock()
	if fn == nil {
		return 0
	}
	return uint64(max(fn(), 0))
}

// goOnFree is the free space from which paused VMs go on.
func (d *Driver) goOnFree() uint64 { return max(d.keepFree()/4*3, ioErrorFree) }

// guardDisk pauses and continues one VM by the lines above until it exits or
// the driver closes.
func (d *Driver) guardDisk(m *machine, r *run) {
	wrote := int64(-1) // its counter at the last look above the first line
	repeats := 0       // of a write that failed with room on the drive
	for wait := diskPoll; ; {
		select {
		case <-r.exited:
			return
		case <-d.ctx.Done():
			return
		case <-time.After(wait):
		}
		free, err := dataDirFree(d.opt.DataDir)
		if err != nil {
			continue
		}
		keep := d.keepFree()
		if wait = diskPoll; free < keep {
			wait /= 5
		}
		ctx, cancel := context.WithTimeout(d.ctx, 5*time.Second)
		var st struct{ Status string }
		if r.q.cmd(ctx, "query-status", nil, &st) != nil || r.intended.Load() {
			cancel()
			continue
		}
		switch st.Status {
		case "paused", "io-error": // by us, or by qemu at a failed write
			wrote = -1
			r.pausedAt.Store(time.Now().UnixMilli())
			why := proto.PausedDiskFull
			if free >= d.goOnFree() {
				if st.Status == "io-error" {
					repeats++
				}
				if repeats > badWrites {
					why, wait = proto.PausedDiskError, 5*diskPoll
				}
				if err := r.q.cmd(ctx, "cont", nil, nil); err != nil {
					d.opt.Logf("qemu: %s: cont: %v", m.id, err)
				}
			}
			d.setPaused(m, r, why, free)
		case "running":
			if time.Since(time.UnixMilli(r.pausedAt.Load())) > 10*diskPoll {
				repeats = 0
			}
			d.setPaused(m, r, "", free)
			if free >= keep {
				wrote = -1
				break
			}
			_, now, ok := d.writes(ctx, r)
			if ok && free >= keep/2 {
				wrote = now
				break
			}
			share := int64(keep / 32)
			if free < keep/4 {
				share = 0
			} else if r.saving.Load() { // its stop flushes what it holds
				break
			}
			if ok && wrote < 0 {
				wrote = now
			} else if ok && now-wrote > share {
				if err := r.q.cmd(ctx, "stop", nil, nil); err != nil {
					d.opt.Logf("qemu: %s: stop: %v", m.id, err)
					break
				}
				r.pausedAt.Store(time.Now().UnixMilli())
				d.setPaused(m, r, proto.PausedDiskFull, free)
			}
		}
		cancel()
	}
}

// setPaused records why the VM is paused ("" = it is not) and reports a change.
func (d *Driver) setPaused(m *machine, r *run, why string, free uint64) {
	d.mu.Lock()
	same := m.st.Paused == why || m.run != r
	d.mu.Unlock()
	if same {
		return
	}
	switch why {
	case "":
		d.opt.Logf("qemu: %s: goes on (%d MiB free on the drive)", m.id, free>>20)
	case proto.PausedDiskError:
		d.opt.Logf("qemu: %s: paused: the drive refuses a write although %d MiB are free", m.id, free>>20)
	default:
		d.opt.Logf("qemu: %s: paused: %d MiB free on the drive; goes on at %d MiB", m.id, free>>20, d.goOnFree()>>20)
	}
	d.update(m, func() { m.st.Paused = why })
}

// Unpause (vm.DiskPauser) lets a VM paused for a full drive write once more, so
// that its guest can save what it holds in memory before a stop. on = false
// ends that. It reports whether the VM was paused.
func (d *Driver) Unpause(ctx context.Context, id string, on bool) bool {
	d.mu.Lock()
	m := d.vms[id]
	var r *run
	paused := false
	if m != nil {
		r, paused = m.run, m.st.Paused != ""
	}
	d.mu.Unlock()
	if r == nil || !r.alive() {
		return false
	}
	r.saving.Store(on)
	if on && paused {
		if err := r.q.cmd(ctx, "cont", nil, nil); err != nil {
			d.opt.Logf("qemu: %s: cont before its stop: %v", id, err)
		}
	}
	return paused
}

// paused: by guardDisk, or by qemu at a failed write.
func (q *qmp) paused(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var st struct{ Status string }
	return q.cmd(ctx, "query-status", nil, &st) == nil && (st.Status == "paused" || st.Status == "io-error")
}
