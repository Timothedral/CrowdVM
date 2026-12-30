//go:build !linux && !windows

package qemu

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func canShareGPU() error { return errors.New("needs Linux or Windows") }

func defaultAccel() string { return "tcg" }

func qmpEndpoint(dir string) (arg, network, addr string, err error) {
	p := filepath.Join(dir, "qmp.sock")
	os.Remove(p)
	return "unix:" + p + ",server=on,wait=off", "unix", p, nil
}

func sysProcAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

func startIdle(cmd *exec.Cmd) error { return errors.New("spare sandboxes need Linux or Windows") }

func startLower(cmd *exec.Cmd, _ int) error { return cmd.Start() }

func pidIsOurs(pid int, marker string) bool { return false }
