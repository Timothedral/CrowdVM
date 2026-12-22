package cli

import (
	"testing"

	"github.com/crowdvm/crowdvm/internal/client"
)

func TestStateAndHealth(t *testing.T) {
	for want, s := range map[string]client.Sandbox{
		"ready":                               {State: "ready", Health: "ok"},
		"paused (node_disk_full)":             {State: "ready", Health: "degraded", HealthReason: "node_disk_full"},
		"ready (degraded: guest_unreachable)": {State: "ready", Health: "degraded", HealthReason: "guest_unreachable"},
	} {
		if got := stateAndHealth(s); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
