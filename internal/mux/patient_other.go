//go:build !linux && !windows

package mux

import "syscall"

// Patient: see patient_linux.go.
func Patient(_, _ string, _ syscall.RawConn) error { return nil }
