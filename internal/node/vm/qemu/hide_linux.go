package qemu

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// HideCommand is the hidden crowdvm-node command that ends in ExecHidden.
const HideCommand = "exec-hidden"

// hideDevices makes cmd run without the device files at paths: the NVIDIA
// libraries open every GPU they can see and keep it open, and then it can not be
// moved to VFIO for another VM. cmd gets a mount namespace of its own, for which
// an ordinary user needs a user namespace too. Its pid stays the same.
func hideDevices(cmd *exec.Cmd, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	self = strings.TrimSuffix(self, " (deleted)") // an update put a new one there
	cmd.Args = append([]string{self, HideCommand, strings.Join(paths, ","), cmd.Path}, cmd.Args[1:]...)
	cmd.Path = self
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	a := cmd.SysProcAttr
	a.Cloneflags |= unix.CLONE_NEWUSER | unix.CLONE_NEWNS
	a.UidMappings = []syscall.SysProcIDMap{{ContainerID: os.Getuid(), HostID: os.Getuid(), Size: 1}}
	a.GidMappings = []syscall.SysProcIDMap{{ContainerID: os.Getgid(), HostID: os.Getgid(), Size: 1}}
	a.AmbientCaps = []uintptr{unix.CAP_SYS_ADMIN} // to mount, until ExecHidden drops it
	return nil
}

// ExecHidden runs args[1:] in place of this process, with the files that args[0]
// lists (comma separated) made unreadable. hideDevices started this process.
func ExecHidden(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: " + HideCommand + " FILE,... COMMAND ARG...")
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
	for _, p := range strings.Split(args[0], ",") {
		if err := unix.Mount(f.Name(), p, "", unix.MS_BIND, ""); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("hide %s: %w", p, err)
		}
	}
	os.Remove(f.Name())
	if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
		return err
	}
	return unix.Exec(args[1], args[1:], os.Environ())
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
