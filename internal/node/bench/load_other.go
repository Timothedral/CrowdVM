//go:build !linux && !windows

package bench

import "github.com/crowdvm/crowdvm/internal/proto"

func cpuTimes() (busy, total uint64, ok bool) { return 0, 0, false }

func pressure(*proto.HostLoad) {}
