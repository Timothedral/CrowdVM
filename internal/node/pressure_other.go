//go:build !linux

package node

import "time"

func threadTimes(int) map[string]threadTime { return nil }
func probeCore() time.Duration              { return 0 }
func cpuMHz() float64                       { return 0 }
