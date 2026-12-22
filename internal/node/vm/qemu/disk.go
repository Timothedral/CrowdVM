package qemu

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/vm"
)

// diskMode is how qemu opens a sandbox's disk files. The zero value is
// qemu's default: the host page cache and its thread pool. Under write load
// that cache fills with gigabytes of dirty data, and while the host drains
// it every VM's reads and every other writer on the filesystem stall.
// cache=none (O_DIRECT) makes each VM wait only on its own requests.
type diskMode struct {
	cache string // "" | "none" | "writeback"
	aio   string // "" | "io_uring" | "native" | "threads"
}

// drive is the -drive suboptions; the implicit nodes under it inherit them.
func (m diskMode) drive() string {
	s := ""
	if m.cache != "" {
		s += ",cache=" + m.cache
	}
	if m.aio != "" {
		s += ",aio=" + m.aio
	}
	return s
}

// file is the same for an explicit -blockdev file node (lazy chains).
func (m diskMode) file() string {
	s := ""
	if m.cache == "none" {
		s += ",cache.direct=on"
	}
	if m.aio != "" {
		s += ",aio=" + m.aio
	}
	return s
}

// fileQMP adds the same to a QMP blockdev-add of a file node.
func (m diskMode) fileQMP(opts map[string]any) map[string]any {
	if m.cache == "none" {
		opts["cache"] = map[string]any{"direct": true}
	}
	if m.aio != "" {
		opts["aio"] = m.aio
	}
	return opts
}

// pickDiskMode chooses the disk mode on Linux: cache=none with io_uring,
// else native, else threads. O_DIRECT fails on some filesystems (older
// tmpfs, some overlay, ecryptfs and ZFS setups) and io_uring can be off
// (kernel.io_uring_disabled, old kernels, seccomp), so each candidate is
// tried on the real binary in the data dir. With no setting given and no
// candidate working, disks keep qemu's default; a setting that does not
// work is an error.
func (d *Driver) pickDiskMode(cache, aio string) (diskMode, error) {
	if runtime.GOOS != "linux" {
		if cache != "" || aio != "" {
			return diskMode{}, errors.New("disk-cache and disk-aio need a Linux node")
		}
		return diskMode{}, nil
	}
	aios := []string{aio}
	if aio == "" {
		aios = []string{"io_uring", "native", "threads"}
	}
	var err error
	for _, a := range aios {
		m := diskMode{cache: cache, aio: a}
		if m.cache == "" {
			m.cache = "none"
		}
		if err = d.probeDisk(m); err == nil {
			d.opt.Logf("qemu: sandbox disks use cache=%s aio=%s", m.cache, m.aio)
			return m, nil
		}
		d.opt.Logf("qemu: disk mode not available: %v", err)
	}
	if cache != "" || aio != "" {
		return diskMode{}, fmt.Errorf("disk-cache %q, disk-aio %q: %w", cache, aio, err)
	}
	d.opt.Logf("qemu: WARNING: sandbox disks use the host page cache, so heavy writes can stall all sandboxes: %v", err)
	return diskMode{}, nil
}

// pickIOThread reports whether sandbox disks get an iothread. From 10.2 on,
// qemu's iothreads wait for events inside io_uring and the kernel counts that
// as I/O wait: one idle sandbox puts the host's PSI io "full" near 100%, and
// the server takes the node's disk for stalled. The main loop waits in poll.
// The fix in 11.1.4 needs a build against liburing 2.10 and a recent kernel,
// which the version does not tell. A version that cannot be read keeps the
// iothread.
func (d *Driver) pickIOThread() bool {
	out, _ := exec.Command(d.qemu, "--version").Output()
	// "QEMU emulator version 10.2.1 (Debian 1:10.2.1+ds-1ubuntu3.4)"
	_, s, _ := strings.Cut(string(out), "version ")
	var major, minor int
	fmt.Sscanf(s, "%d.%d", &major, &minor)
	if major < 10 || major == 10 && minor < 2 {
		return true
	}
	d.opt.Logf("qemu: no iothread for sandbox disks: QEMU %d.%d can count an idle one as I/O wait", major, minor)
	return false
}

// probeDisk opens a file in the disks directory the way args opens a disk.
func (d *Driver) probeDisk(m diskMode) error {
	f, err := os.CreateTemp(filepath.Join(d.opt.DataDir, "disks"), ".probe-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = f.Truncate(1 << 20)
	f.Close()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a := []string{"-nodefaults", "-no-user-config", "-display", "none", "-machine", "none", "-monitor", "stdio"}
	if d.seccomp {
		a = append(a, "-sandbox", seccompArg)
	}
	a = append(a, "-drive", "file="+strings.ReplaceAll(f.Name(), ",", ",,")+",if=none,format=raw"+m.drive())
	cmd := exec.CommandContext(ctx, d.qemu, a...)
	cmd.Stdin = strings.NewReader("quit\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		return fmt.Errorf("cache=%s aio=%s: %v: %s", m.cache, m.aio, err, lines[len(lines)-1])
	}
	return nil
}

// throttle is the -drive suboptions that hold a sandbox's disks to its vCPU
// share of the node's disk budget, in one throttle group per sandbox (#27).
// The limits sit on the drive, above the block nodes, so they also cover
// lazy chains and stay through live snapshots, block-stream and hydration.
func (d *Driver) throttle(vcpu int) string {
	bps, iops := d.share(vcpu)
	s := ""
	if bps > 0 {
		s += fmt.Sprintf(",throttling.bps-total=%d", bps)
	}
	if iops > 0 {
		s += fmt.Sprintf(",throttling.iops-total=%d", iops)
	}
	if s == "" {
		return ""
	}
	return s + ",throttling.group=sb"
}

// share is the bytes/s and IOPS of the node's disk budget that vcpu vCPUs
// get (0 = unlimited).
func (d *Driver) share(vcpu int) (bps, iops int64) {
	cpus := max(d.opt.CPUs, 1)
	vcpu = min(max(vcpu, 1), cpus)
	part := func(total int64) int64 {
		if total <= 0 {
			return 0
		}
		return max(1, total*int64(vcpu)/int64(cpus)) // 0 would be unlimited
	}
	return part(int64(d.opt.DiskMBps) * 1e6), part(int64(d.opt.DiskIOPS))
}

// logDiskBudget logs the budget at start, and warns when it is too small
// for sandboxes to boot in reasonable time.
func (d *Driver) logDiskBudget() {
	if d.opt.DiskMBps <= 0 && d.opt.DiskIOPS <= 0 {
		return
	}
	d.opt.Logf("qemu: sandbox disks share %d MB/s and %d IOPS by vCPU (0 = unlimited)", d.opt.DiskMBps, d.opt.DiskIOPS)
	// Booting reads ~150 MB in ~6000 requests: below this, minutes.
	if bps, iops := d.share(2); (bps > 0 && bps < 5e6) || (iops > 0 && iops < 200) {
		d.opt.Logf("qemu: WARNING: a 2-vCPU sandbox gets only %d kB/s and %d IOPS of the disk budget (0 = unlimited), "+
			"so sandboxes boot slowly and can hit the boot timeout; raise disk-mbps/disk-iops or lower cpus", bps/1000, iops)
	}
}

// rethrottle sets an adopted VM's drives to its current share, so a node
// restart applies a new, changed or removed budget (or cpus) to running
// sandboxes too, not only at their next boot.
func (d *Driver) rethrottle(m *machine, q *qmp) {
	bps, iops := d.share(m.rec.Spec.Size.VCPU)
	ctx, cancel := context.WithTimeout(d.ctx, 3*time.Second)
	defer cancel()
	var blocks []struct{ Device, Qdev string }
	if err := q.cmd(ctx, "query-block", nil, &blocks); err != nil {
		d.opt.Logf("qemu: %s: disk limits not updated: %v", m.id, err)
		return
	}
	for _, b := range blocks {
		if b.Device != "disk0" && b.Device != "cfg" {
			continue
		}
		// By the device's QOM path: the "device" argument is deprecated,
		// and "id" with a qdev id does not reach a virtio-blk-pci drive.
		args := map[string]any{"id": b.Qdev, "bps": bps, "bps_rd": 0, "bps_wr": 0, "iops": iops, "iops_rd": 0, "iops_wr": 0}
		if bps > 0 || iops > 0 {
			args["group"] = "sb"
		}
		if err := q.cmd(ctx, "block_set_io_throttle", args, nil); err != nil {
			d.opt.Logf("qemu: %s: disk limit of %s not updated: %v", m.id, b.Device, err)
		}
	}
}

// DiskCounters asks qemu what the VM's disk did.
func (d *Driver) DiskCounters(ctx context.Context, id string) (vm.DiskCounters, error) {
	d.mu.Lock()
	m := d.vms[id]
	if m == nil || m.run == nil || !m.run.alive() {
		d.mu.Unlock()
		return vm.DiskCounters{}, fmt.Errorf("%s: %w", id, vm.ErrNotFound)
	}
	q := m.run.q
	d.mu.Unlock()
	if !q.mu.TryLock() { // e.g. a snapshot, for minutes: no answer now
		return vm.DiskCounters{}, errors.New("qmp is busy")
	}
	q.mu.Unlock()
	var stats []struct {
		Device string `json:"device"`
		Stats  struct {
			RdB  int64 `json:"rd_bytes"`
			WrB  int64 `json:"wr_bytes"`
			Rd   int64 `json:"rd_operations"`
			Wr   int64 `json:"wr_operations"`
			Fl   int64 `json:"flush_operations"`
			RdNs int64 `json:"rd_total_time_ns"`
			WrNs int64 `json:"wr_total_time_ns"`
			FlNs int64 `json:"flush_total_time_ns"`
		} `json:"stats"`
	}
	if err := q.cmd(ctx, "query-blockstats", nil, &stats); err != nil {
		return vm.DiskCounters{}, err
	}
	for _, b := range stats {
		if s := b.Stats; b.Device == "disk0" {
			return vm.DiskCounters{ReadBytes: s.RdB, WriteBytes: s.WrB, Reads: s.Rd, Writes: s.Wr + s.Fl, ReadNs: s.RdNs, WriteNs: s.WrNs + s.FlNs}, nil
		}
	}
	return vm.DiskCounters{}, errors.New("no disk0 in query-blockstats")
}
