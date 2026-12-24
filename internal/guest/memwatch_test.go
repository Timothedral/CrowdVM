package guest

import (
	"testing"
	"time"
)

func TestMemoryPeak(t *testing.T) {
	s, stop := &sampler{}, make(chan struct{})
	close(stop)
	s.memPeak.Store(1 << 60)
	s.watchMemory(stop)
	if s.memPeak.Load() != 1<<60 {
		t.Error("the peak fell")
	}
	s.memPeak.Store(0)
	s.watchMemory(stop)
	if mi := meminfo(); s.memPeak.Load() <= 0 || s.memPeak.Load() > mi["MemTotal"] {
		t.Errorf("peak %d of %d", s.memPeak.Load(), mi["MemTotal"])
	}
	if t0 := time.Now(); oomKills() < 0 || time.Since(t0) > time.Second {
		t.Error("oom_kill")
	}
}
