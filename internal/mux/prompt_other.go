//go:build !linux

package mux

func limitUnsent(uintptr, int) {}
