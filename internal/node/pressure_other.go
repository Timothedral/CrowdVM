//go:build !linux

package node

import "time"

func schedTimes(int) (run, wait uint64) { return 0, 0 }

func probeCore() time.Duration { return 0 }
