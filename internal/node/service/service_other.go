//go:build !linux && !windows

package service

import (
	"context"
	"errors"
	"io"
)

func Install(Options, io.Writer) error { return errors.New("install-service: unsupported OS") }
func Uninstall(io.Writer) error        { return errors.New("uninstall-service: unsupported OS") }

// Refresh: no service unit to keep current here.
func Refresh(io.Writer) (bool, error) { return false, nil }

// RunService: no service manager integration; handled = false.
func RunService(func(context.Context) error) (bool, error) { return false, nil }

// RestartsOnExit: no service manager here restarts the node.
func RestartsOnExit() bool { return false }

// RestartTask: logon tasks are for Windows.
func RestartTask(string, []string, func() bool) error { return ErrNoTask }
