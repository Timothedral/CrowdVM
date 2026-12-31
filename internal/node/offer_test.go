package node

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSetOffer(t *testing.T) {
	now := time.Now()
	c := Config{CPUs: 16, MemoryMiB: 65536}
	for _, s := range []struct {
		val, offer string
		vcpu, mem  int
		wait       time.Duration
	}{{"half", OfferHalf, 8, 32768, -1}, {"off 10m", OfferOff, 8, 32768, 10 * time.Minute}, {"off", OfferOff, 8, 32768, 0}, {"full", OfferFull, 16, 65536, -1}} {
		if err := c.setOffer(s.val, now); err != nil {
			t.Fatal(err)
		}
		cp := c.Capacity()
		if c.Offer() != s.offer || cp.VCPU != s.vcpu || cp.MemoryMiB != s.mem || c.EffectivePause(now).Paused != (s.wait >= 0) {
			t.Errorf("%s: %s %+v", s.val, c.Offer(), cp)
		}
		if (c.LeaveAt != nil) != (s.wait >= 0) || c.LeaveAt != nil && c.LeaveAt.Sub(now).Round(time.Second) != s.wait {
			t.Errorf("%s: leaves at %v", s.val, c.LeaveAt)
		}
		if v, _ := c.Get("cpus"); v != "16" { // the page saves what it reads
			t.Errorf("%s: cpus setting %s", s.val, v)
		}
	}
	for _, v := range []string{"", "some", "off soon", "off -5m", "off 25h", "half 10m"} {
		if c.setOffer(v, now) == nil {
			t.Errorf("%q was accepted", v)
		}
	}
	_ = c.setOffer("off", now)
	if err := c.Set("paused", "false"); err != nil || c.Offer() != OfferFull || c.LeaveAt != nil {
		t.Errorf("resumed on the page: %s %v", c.Offer(), err)
	}
}

// The server hears of the switch at once, and it is saved.
func TestOfferReachesServer(t *testing.T) {
	old := HeartbeatInterval
	HeartbeatInterval = time.Hour
	defer func() { HeartbeatInterval = old }()
	h := start(t, nil)
	srv := httptest.NewServer(h.node.UIHandler("tok"))
	defer srv.Close()
	set := func(val string) {
		t.Helper()
		if r := uiPost(t, http.DefaultClient, srv.URL+"/api/config", "tok", `{"key":"offer","value":"`+val+`"}`); r.StatusCode != 200 {
			t.Fatalf("%s: %d", val, r.StatusCode)
		}
	}
	last := func(ok func(*time.Time, int) bool) func() bool {
		return func() bool {
			h.srv.mu.Lock()
			defer h.srv.mu.Unlock()
			for i := len(h.srv.beats) - 1; i >= 0; i-- {
				if in := h.srv.beats[i].Info; in != nil {
					return ok(in.LeaveAt, in.Capacity.VCPU)
				}
			}
			return false
		}
	}
	set("half")
	waitFor(t, "half at the server", last(func(at *time.Time, cpus int) bool { return at == nil && cpus == 4 }))
	set("off 10m")
	st := h.node.Status()
	waitFor(t, "off at the server", last(func(at *time.Time, _ int) bool { return at != nil && at.Equal(*st.LeaveAt) }))
	if disk, _ := LoadConfig(h.cfg.DataDir); disk.LeaveAt == nil || !disk.LeaveAt.Equal(*st.LeaveAt) || !disk.Half {
		t.Fatalf("saved: %+v", disk.LeaveAt)
	}
	set("full")
	waitFor(t, "full at the server", last(func(at *time.Time, cpus int) bool { return at == nil && cpus == 8 }))
}
