package qemu

import (
	"errors"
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

var d3d11CreateDevice = windows.NewLazySystemDLL("d3d11.dll").NewProc("D3D11CreateDevice")

// canShareGPU: SDL opens a window, which nobody sees only in session 0 (the
// installed node). A card without Direct3D 11 (before about 2010) has less
// OpenGL than Mesa's software renderer in the guest.
func canShareGPU() error {
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil || session != 0 {
		return errors.New("the node must run in the background, not in your session")
	}
	if err := d3d11CreateDevice.Find(); err != nil {
		return err
	}
	var level uint32
	// The default adapter, driver type hardware (1), SDK version 7.
	if hr, _, _ := d3d11CreateDevice.Call(0, 1, 0, 0, 0, 0, 7, 0, uintptr(unsafe.Pointer(&level)), 0); int32(hr) < 0 {
		return fmt.Errorf("no graphics card with a driver (0x%x)", uint32(hr))
	}
	if level < 0xb000 { // D3D_FEATURE_LEVEL_11_0
		return errors.New("the graphics card is too old (no Direct3D 11): software rendering offers more")
	}
	return nil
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
