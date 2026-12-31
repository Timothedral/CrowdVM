package node

import (
	"fmt"
	"strings"
	"time"
)

// What the owner offers (setting "offer"): the switch of the tray icon.
const (
	OfferFull   = "full"   // everything the settings allow
	OfferHalf   = "half"   // half of the CPUs and memory
	OfferOff    = "off"    // nothing: running sandboxes move to other nodes
	OfferPaused = "paused" // only read: no new sandboxes, running ones stay
)

// maxLeave is the server's MaxEvacuationGrace.
const maxLeave = 24 * time.Hour

// Offer is the chosen setting. The schedule still applies to full and half.
func (c Config) Offer() string {
	switch {
	case c.LeaveAt != nil:
		return OfferOff
	case c.Paused:
		return OfferPaused
	case c.Half:
		return OfferHalf
	}
	return OfferFull
}

// setOffer takes "full", "half" and "off [duration]": how long running
// sandboxes may stay (default: not at all).
func (c *Config) setOffer(val string, now time.Time) error {
	mode, in, _ := strings.Cut(strings.TrimSpace(val), " ")
	var wait time.Duration
	if in != "" {
		var err error
		if wait, err = time.ParseDuration(strings.TrimSpace(in)); err != nil || wait < 0 || wait > maxLeave || mode != OfferOff {
			return fmt.Errorf("offer must be full, half, off or \"off 10m\" (at most 24h)")
		}
	}
	switch mode {
	case OfferFull, OfferHalf:
		c.Paused, c.LeaveAt, c.Half = false, nil, mode == OfferHalf
	case OfferOff:
		at := now.Add(wait).Truncate(time.Millisecond) // as the server stores it
		c.Paused, c.LeaveAt = true, &at
	default:
		return fmt.Errorf("offer must be full, half, off or \"off 10m\"")
	}
	return nil
}
