package main

import (
	"bytes"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/node"
	"github.com/crowdvm/crowdvm/internal/proto"
)

func TestTrayView(t *testing.T) {
	now := time.Now()
	soon := now.Add(9 * time.Minute)
	st := func(offer string, vms int, edit func(*node.Status)) *node.Status {
		s := &node.Status{Offer: offer, FullCapacity: proto.Capacity{VCPU: 16, MemoryMiB: 64190}, VMs: make([]node.VMView, vms)}
		s.Connection.Connected = true
		if edit != nil {
			edit(s)
		}
		return s
	}
	for name, c := range map[string]struct {
		st      *node.Status
		icon    string
		checked int
		info    string
	}{
		"not running": {nil, "off", -1, "Node not running"},
		"full":        {st(node.OfferFull, 2, nil), "full", 0, "2 sandboxes"},
		"half":        {st(node.OfferHalf, 1, nil), "half", 1, "1 sandbox "},
		"soon":        {st(node.OfferOff, 1, func(s *node.Status) { s.LeaveAt = &soon }), "leaving", 2, soon.Local().Format("15:04")},
		"saving":      {st(node.OfferOff, 1, func(s *node.Status) { s.LeaveAt = &now }), "leaving", 3, "1 sandbox"},
		"off":         {st(node.OfferOff, 0, func(s *node.Status) { s.LeaveAt = &soon }), "off", 3, "Off"},
		"paused":      {st(node.OfferPaused, 0, nil), "off", -1, "Paused"},
		"drained":     {st(node.OfferFull, 0, func(s *node.Status) { s.Drained = true }), "off", 0, "No new sandboxes (drained from dashboard)"},
		"no server":   {st(node.OfferHalf, 0, func(s *node.Status) { s.Connection.Connected = false }), "off", 1, "Server disconnected"},
	} {
		v := trayView(c.st, now)
		if v.icon != c.icon || v.checked != c.checked || !strings.Contains(v.info, c.info) {
			t.Errorf("%s: %+v", name, v)
		}
		if c.st != nil && (!strings.Contains(v.items[0], "Full (16 CPUs, 63 GB)") || !strings.Contains(v.items[1], "Half (8 CPUs, 31 GB)")) {
			t.Errorf("%s: %q", name, v.items)
		}
		if _, err := png.Decode(bytes.NewReader(trayIcon(v.icon))); err != nil {
			t.Error(err)
		}
	}
}
