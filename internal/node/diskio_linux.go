package node

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// dataDisk names the one physical disk that holds dir (e.g. "nvme0n1"), or
// "" when there is none to name: a filesystem over several disks (RAID,
// LVM, multi-device btrfs, ZFS) or a virtual one (loop, zram, tmpfs).
func dataDisk(dir string) string {
	return findDisk("/sys", "/proc/self/mountinfo", dir)
}

func findDisk(sys, mountinfo, dir string) string {
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		dir = d
	}
	b, err := os.ReadFile(mountinfo)
	if err != nil {
		return ""
	}
	// The mount that holds dir: the longest mount point above it (the
	// later one when mounts stack).
	var devno, fstype, source string
	best := -1
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, line := range strings.Split(string(b), "\n") {
		pre, post, ok := strings.Cut(line, " - ")
		f, g := strings.Fields(pre), strings.Fields(post)
		if !ok || len(f) < 5 || len(g) < 2 {
			continue
		}
		mp := unescape.Replace(f[4])
		if (dir == mp || strings.HasPrefix(dir, strings.TrimSuffix(mp, "/")+"/")) && len(mp) >= best {
			best, devno, fstype, source = len(mp), f[2], g[0], g[1]
		}
	}
	if best < 0 {
		return ""
	}
	dev := filepath.Join(sys, "dev/block", devno)
	if fstype == "btrfs" {
		// Its device number is not a block device's: find the filesystem's
		// devices (it has to be just one) by the mounted source.
		if s, err := filepath.EvalSymlinks(source); err == nil {
			source = s // /dev/mapper/x -> /dev/dm-0
		}
		devs, _ := filepath.Glob(filepath.Join(sys, "fs/btrfs/*/devices", filepath.Base(source)))
		if len(devs) != 1 {
			return ""
		}
		if all, _ := os.ReadDir(filepath.Dir(devs[0])); len(all) != 1 {
			return ""
		}
		dev = devs[0]
	}
	// Down from the mounted device to the disk: a partition's parent, a
	// device-mapper device's one underlying device (LVM, LUKS).
	p, err := filepath.EvalSymlinks(dev)
	for err == nil {
		if _, e := os.Stat(filepath.Join(p, "partition")); e == nil {
			p = filepath.Dir(p)
		}
		under, _ := os.ReadDir(filepath.Join(p, "slaves"))
		if len(under) == 0 {
			break
		}
		if len(under) > 1 {
			return ""
		}
		p, err = filepath.EvalSymlinks(filepath.Join(p, "slaves", under[0].Name()))
	}
	if err != nil || strings.Contains(p, "/devices/virtual/") && !strings.Contains(p, "/nvme-subsystem/") {
		return "" // not found, or loop, zram, md and the like (an NVMe multipath head is the drive)
	}
	if _, err := os.Stat(filepath.Join(p, "stat")); err != nil {
		return ""
	}
	return filepath.Base(p)
}

// diskBytes reads what disk (a /sys/block name) read and wrote since boot.
func diskBytes(disk string) (rd, wr uint64, ok bool) {
	if disk == "" {
		return 0, 0, false
	}
	b, err := os.ReadFile(filepath.Join("/sys/block", disk, "stat"))
	f := strings.Fields(string(b))
	if err != nil || len(f) < 7 {
		return 0, 0, false
	}
	r, e1 := strconv.ParseUint(f[2], 10, 64) // sectors read
	w, e2 := strconv.ParseUint(f[6], 10, 64) // sectors written
	return r * 512, w * 512, e1 == nil && e2 == nil
}

// uptime is the time since boot, suspend included (CLOCK_BOOTTIME), or 0.
func uptime() time.Duration {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts) != nil {
		return 0
	}
	return time.Duration(ts.Nano())
}

// procIO reads when process pid started, in clock ticks after boot, and the
// bytes it made the kernel read from and write to storage
// (/proc/<pid>/io read_bytes, write_bytes).
func procIO(pid int) (ticks, rd, wr uint64, ok bool) {
	if pid <= 0 {
		return
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/io", pid))
	if err != nil {
		return
	}
	var seen int
	for _, line := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(line, ": ")
		n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		switch {
		case err != nil:
		case k == "read_bytes":
			rd, seen = n, seen+1
		case k == "write_bytes":
			wr, seen = n, seen+1
		}
	}
	st, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil || seen != 2 {
		return
	}
	// Field 22, starttime, in clock ticks after boot.
	f := strings.Fields(string(st[strings.LastIndexByte(string(st), ')')+1:]))
	if len(f) < 20 {
		return
	}
	ticks, err = strconv.ParseUint(f[19], 10, 64)
	return ticks, rd, wr, err == nil
}
