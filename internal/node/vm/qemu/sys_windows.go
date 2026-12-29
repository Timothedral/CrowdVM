package qemu

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func defaultAccel() string { return "whpx" }

// qmpEndpoint: QEMU on Windows has no unix sockets; use loopback TCP.
func qmpEndpoint(dir string) (arg, network, addr string, err error) {
	port, err := freePort()
	if err != nil {
		return "", "", "", err
	}
	addr = fmt.Sprintf("127.0.0.1:%d", port)
	return "tcp:" + addr + ",server=on,wait=off", "tcp", addr, nil
}

func sysProcAttr() *syscall.SysProcAttr {
	const createNoWindow = 0x08000000
	return &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | createNoWindow}
}

// startIdle starts cmd in the idle priority class, which holds for all its
// threads: they run when no other program wants the CPU.
func startIdle(cmd *exec.Cmd) error {
	cmd.SysProcAttr.CreationFlags |= windows.IDLE_PRIORITY_CLASS
	return cmd.Start()
}

// startLower starts cmd like any other VM: below the normal class it would get
// nothing at all while the others want the whole CPU.
func startLower(cmd *exec.Cmd, _ int) error { return cmd.Start() }

func pidIsOurs(pid int, marker string) bool { return false }

func init() {
	punchHoles = func(f *os.File, holes []extent) error {
		h, got := windows.Handle(f.Fd()), uint32(0)
		// Without this mark the next call would write zeros.
		if err := windows.DeviceIoControl(h, windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &got, nil); err != nil {
			return err
		}
		for _, e := range holes {
			in := [2]int64{e.off, e.off + e.len} // FILE_ZERO_DATA_INFORMATION
			if err := windows.DeviceIoControl(h, windows.FSCTL_SET_ZERO_DATA, (*byte)(unsafe.Pointer(&in)), uint32(unsafe.Sizeof(in)), nil, 0, &got, nil); err != nil {
				return err
			}
		}
		return nil
	}
}
