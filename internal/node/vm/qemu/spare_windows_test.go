package qemu

import (
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

func TestStartIdle(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "pause")
	cmd.SysProcAttr = sysProcAttr()
	if err := startIdle(cmd); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if c, err := windows.GetPriorityClass(h); err != nil || c != windows.IDLE_PRIORITY_CLASS {
		t.Fatalf("priority class %#x, %v", c, err)
	}
}
