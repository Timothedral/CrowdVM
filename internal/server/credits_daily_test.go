package server_test

import (
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

// GET /credits sends 30 days for the dashboard's chart: earnings and usage
// only, each on its UTC day, empty days included, other wallets left out.
func TestCreditsDaily(t *testing.T) {
	env := servertest.New(t)
	u, key := env.NewUser("daily", false)
	other, _ := env.NewUser("daily2", false)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	for _, e := range []struct {
		wallet, kind string
		delta        float64
		at           time.Time
	}{
		{u.ID, "earn", 2, today}, {u.ID, "earn", 1, today}, {u.ID, "usage", -4, today},
		{u.ID, "usage", -5, today.Add(-time.Millisecond)},
		{u.ID, "transfer", 50, today}, {other.ID, "earn", 7, today},
		{u.ID, "earn", 3, today.AddDate(0, 0, -29)}, {u.ID, "earn", 9, today.AddDate(0, 0, -29).Add(-time.Millisecond)},
	} {
		if _, err := env.S.DB.Exec(`INSERT INTO credit_ledger(wallet_id,delta,kind,created_at) VALUES(?,?,?,?)`, e.wallet, e.delta, e.kind, e.at.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	r := env.Do(key, "GET", "/api/v1/credits", nil)
	days, _ := r.JSON["daily"].([]any)
	if r.Status != 200 || len(days) != 30 {
		t.Fatalf("want 30 days: %s", r)
	}
	for i, want := range map[int][2]float64{0: {3, 0}, 1: {0, 0}, 28: {0, 5}, 29: {3, 4}} {
		d := days[i].(map[string]any)
		if d["day"] != today.AddDate(0, 0, i-29).Format("2006-01-02") || d["earned"] != want[0] || d["spent"] != want[1] {
			t.Errorf("day %d: %v, want %v", i, d, want)
		}
	}
}
