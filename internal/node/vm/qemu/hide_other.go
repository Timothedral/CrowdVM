//go:build !linux

package qemu

import (
	"errors"
	"os/exec"
)

func hideDevices(*exec.Cmd, []string) error { return nil }
func renderNode(string) (string, error)     { return "", errors.New("needs Linux") }
func otherGPUs(string) []string             { return nil }
