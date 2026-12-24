package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crowdvm/crowdvm/internal/client"
)

func TestDiagSummary(t *testing.T) {
	var d diagSummary
	for _, l := range strings.Split(strings.TrimSpace(`
{"t":"2026-12-24T10:00:00Z","type":"server","nic":{"inMbit":10,"outMbit":20,"inPeakMbit":40,"outPeakMbit":45},"link":{"busySec":30,"fullSec":6},"traffic":{"files":{"n":2,"up":1048576,"down":0,"relayed":1048576},"exec":{"n":7,"up":10,"down":10,"relayed":0}}}
{"t":"2026-12-24T10:00:00Z","type":"node","name":"am1","vcpuBooked":30,"vcpuShared":60,"memBookedMiB":100,"memSharedMiB":100,"load":{"cpuBusy":0.25},"pingMs":{"p50":3,"p95":12.5,"max":80}}
{"t":"2026-12-24T10:00:00Z","type":"sandbox","vcpu":4,"cpus_used":1,"mem_MiB":2048,"mem_booked_MiB":8192}
{"t":"2026-12-24T10:00:10Z","type":"boot","result":"ok","ms":9000,"steps":{"wait":1000,"guest":8000}}
{"t":"2026-12-24T10:00:20Z","type":"boot","result":"out_of_capacity","ms":900000,"steps":{"unfinished":900000}}
{"t":"2026-12-24T10:01:00Z","type":"transfer","kind":"image","direction":"download","bytes":10000000,"fromPeer":10000000,"ms":1000}
{"t":"2026-12-24T10:01:00Z","type":"from a newer server"}`), "\n") {
		var r client.Object
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatal(err)
		}
		d.add(r)
	}
	var b strings.Builder
	d.print(&b)
	got := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{"1 minutes recorded", "in 10.0 10.0 40.0", "out 20.0 20.0 45.0", "ran 50.0% of the time; the link was full 10.0%",
		"files 2 1.0 MiB 0 B 1.0 MiB 100.0% exec 7", "am1 50.0% 100.0% 25.0% 12.5 ms", "used 25% of the CPU they booked and held 25% of the memory",
		"Boots: 1 ok, 1 out_of_capacity", "all 9.0 s", "guest 8.0 s", "image download 1 0 9.5 MiB 9.5 MiB 80.0 Mbit/s"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing in\n%s", want, b.String())
		}
	}

	b.Reset()
	new(diagSummary).print(&b)
	if !strings.Contains(b.String(), "Nothing recorded yet") {
		t.Errorf("empty: %q", b.String())
	}
}
