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
