package guest

import (
	"os"
	"path/filepath"
	"testing"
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
	log := filepath.Join(t.TempDir(), "kmsg")
	const all = "6,1,5,-;oom-kill:constraint=CONSTRAINT_"
	records := []string{
		all + "NONE,nodemask=(null),cpuset=/,mems_allowed=0,global_oom,task_memcg=/system.slice/docker-1.scope,task=ld,pid=7,uid=0\n",
		all + "MEMCG,nodemask=(null),cpuset=/,mems_allowed=0,oom_memcg=/user.slice,task_memcg=/user.slice/x,task=ld,pid=8,uid=0\n",
		all + "MEMCG,nodemask=(null),cpuset=/,mems_allowed=0,oom_memcg=/system.slice/run-1.service,task_memcg=/system.slice/run-1.service,task=x,pid=9,uid=0\n",
	}
	for i, want := range []int64{1, 1, 0} {
		if err := os.WriteFile(log, []byte(records[i]), 0o600); err != nil {
			t.Fatal(err)
		}
		if n := oomKills(log); n != want {
			t.Errorf("%d kills, want %d: %s", n, want, records[i])
		}
	}
}
