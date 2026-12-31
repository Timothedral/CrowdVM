//go:build !linux

package qemu

import (
	"errors"
	"os/exec"
)

func startHiding(cmd *exec.Cmd, _ string, _ []string, start func(*exec.Cmd) error) error {
	return start(cmd)
}
func renderNode(string) (string, error) { return "", errors.New("needs Linux") }
func otherGPUs(string) []string         { return nil }
