//go:build !linux && !windows

package node

import "time"

func processCPU(int) time.Duration { return 0 }
