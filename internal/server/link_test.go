package server_test

import (
	"testing"

	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

func TestAdminLink(t *testing.T) {
	env := servertest.New(t)
	r := env.Do(env.AdminKey, "GET", "/api/v1/admin/link", nil)
	if r.Status != 200 {
		t.Fatalf("status %d", r.Status)
	}
	for _, k := range []string{"toServerMbit", "fromServerMbit", "transfers", "transfersOnFullLink", "roundTripMs", "shortestRoundTripMs"} {
		if _, ok := r.Get(k).(float64); !ok {
			t.Errorf("%s: %v", k, r.Get(k))
		}
	}
	if r := env.Do("", "GET", "/api/v1/admin/link", nil); r.Status != 401 {
		t.Errorf("without a key: status %d", r.Status)
	}
}
