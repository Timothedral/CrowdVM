package server

import (
	"context"
	"time"

	"github.com/crowdvm/crowdvm/internal/mux"
)

// The state of the server's link (mux.Pace): GET /admin/link and, while the
// link is full, one line in the log per minute.

func (s *Server) handleAdminLink(c *Ctx) error {
	st := mux.Pacing()
	return c.OK(200, "admin.link", map[string]any{
		"toServerMbit":        mbit(st.ToServer),
		"fromServerMbit":      mbit(st.FromServer),
		"transfers":           st.Bulk,
		"transfersOnFullLink": st.Queued,
		"roundTripMs":         ms(st.RTT),
		"shortestRoundTripMs": ms(st.Shortest),
	})
}

func (s *Server) linkLoop(ctx context.Context) {
	every(ctx, time.Minute, func() {
		if st := mux.Pacing(); st.Queued > 0 {
			s.Log.Info("network link full: transfers are paced so that small calls stay quick",
				"toServerMbit", mbit(st.ToServer), "fromServerMbit", mbit(st.FromServer), "transfers", st.Queued,
				"roundTripMs", ms(st.RTT), "shortestRoundTripMs", ms(st.Shortest))
		}
	})
}

func mbit(bytesPerSec float64) float64 { return float64(int(bytesPerSec*8/1e5)) / 10 }
func ms(d time.Duration) float64       { return float64(d/(100*time.Microsecond)) / 10 }
