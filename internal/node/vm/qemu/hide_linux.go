package qemu

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// HideCommand is the hidden crowdvm-node command that ends in ExecHidden.
const HideCommand = "exec-hidden"

// undumped is held while the node may be read through /proc, see startHiding.
var undumped sync.Mutex

// startHiding starts cmd without the device files at paths and with node, its
// own GPU's render node, as the only file in /dev/dri: the NVIDIA libraries open
// every GPU they can see and keep it open, and then it can not be moved to VFIO
// for another VM. cmd gets a mount namespace of its own, for which an ordinary
// user needs a user namespace too. Its pid stays the same.
func startHiding(cmd *exec.Cmd, node string, paths []string, start func(*exec.Cmd) error) error {
	if len(paths) == 0 {
		return start(cmd)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	self = strings.TrimSuffix(self, " (deleted)") // an update put a new one there
	cmd.Args = append([]string{self, HideCommand, node, strings.Join(paths, ","), cmd.Path}, cmd.Args[1:]...)
	cmd.Path = self
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	a := cmd.SysProcAttr
	a.Cloneflags |= unix.CLONE_NEWUSER | unix.CLONE_NEWNS
	a.UidMappings = []syscall.SysProcIDMap{{ContainerID: os.Getuid(), HostID: os.Getuid(), Size: 1}}
	a.GidMappings = []syscall.SysProcIDMap{{ContainerID: os.Getgid(), HostID: os.Getgid(), Size: 1}}
	a.AmbientCaps = []uintptr{unix.CAP_SYS_ADMIN} // to mount, until ExecHidden drops it
	// The node turned dumps off (node.NoDumps), and then root owns the child's
	// uid_map in /proc and we may not write it. So allow them until it runs.
	undumped.Lock()
	defer undumped.Unlock()
	if v, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err == nil && v != 1 {
		if err := unix.Prctl(unix.PR_SET_DUMPABLE, 1, 0, 0, 0); err != nil {
			return err
		}
		defer unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) //nolint:errcheck // 0 is always valid
	}
	return start(cmd)
}

// ExecHidden runs args[2:] in place of this process, with args[0] alone in its
// directory and the files that args[1] lists (comma separated) made unreadable.
// A GPU that gets its driver later does not show up there either. startHiding started this process.
func ExecHidden(args []string) error {
	if len(args) < 3 {
		return errors.New("usage: " + HideCommand + " NODE FILE,... COMMAND ARG...")
	}
	runtime.LockOSThread() // the capabilities are the thread's
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("mounts: %w (Ubuntu: `sudo crowdvm-node gpu setup` allows it)", err)
	}
	f, err := os.CreateTemp("", "crowdvm-hidden-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	f.Close()
	if err := os.Chmod(f.Name(), 0); err != nil {
		return err
	}
	for _, p := range strings.Split(args[1], ",") {
		if err := unix.Mount(f.Name(), p, "", unix.MS_BIND, ""); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("hide %s: %w", p, err)
		}
	}
	os.Remove(f.Name())
	if err := onlyFile(args[0]); err != nil {
		return fmt.Errorf("hide the GPUs next to %s: %w", args[0], err)
	}
	if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
		return err
	}
	return unix.Exec(args[2], args[2:], os.Environ())
}

// onlyFile puts a directory with nothing but path over the one path is in.
func onlyFile(path string) error {
	dir, err := os.MkdirTemp("", "crowdvm-dri-")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	if err := unix.Mount("tmpfs", dir, "tmpfs", unix.MS_NOSUID|unix.MS_NOEXEC, "size=64k,mode=755"); err != nil {
		return err
	}
	only := filepath.Join(dir, filepath.Base(path))
	if err := os.WriteFile(only, nil, 0o600); err != nil {
		return err
	}
	if err := unix.Mount(path, only, "", unix.MS_BIND, ""); err != nil {
		return err
	}
	return unix.Mount(dir, filepath.Dir(path), "", unix.MS_MOVE, "")
}

// renderNode is the DRM render node of the GPU at PCI address addr.
func renderNode(addr string) (string, error) {
	m, _ := filepath.Glob(filepath.Join("/sys/bus/pci/devices", addr, "drm/renderD*"))
	if len(m) == 0 {
		return "", fmt.Errorf("GPU %s has no render node: its driver is not loaded or too old", addr)
	}
	return "/dev/dri/" + filepath.Base(m[0]), nil
}

// otherGPUs lists the NVIDIA device files of all GPUs but the one of render node.
func otherGPUs(node string) []string {
	dev, err := filepath.EvalSymlinks(filepath.Join("/sys/class/drm", filepath.Base(node), "device"))
	if err != nil {
		return nil
	}
	info, _ := os.ReadFile(filepath.Join("/proc/driver/nvidia/gpus", filepath.Base(dev), "information"))
	return nvidiaExcept(string(info), func() []string { m, _ := filepath.Glob("/dev/nvidia[0-9]*"); return m }())
}

func nvidiaExcept(info string, all []string) (out []string) {
	_, minor, ok := strings.Cut(info, "Device Minor:")
	if !ok {
		return nil // another vendor's: its driver opens only what it uses
	}
	minor, _, _ = strings.Cut(strings.TrimSpace(minor), "\n")
	for _, p := range all {
		if p != "/dev/nvidia"+minor {
			out = append(out, p)
		}
	}
	return out
}
