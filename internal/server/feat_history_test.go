package server

import (
	"testing"
	"time"
)

// A quiet sandbox is asked in every fifth tick, a busy one in each.
func TestHistoryDue(t *testing.T) {
	h := &histState{}
	asked := func() (n int) {
		for tick := range 20 {
			if h.due("bx_1", tick) {
				n++
			}
		}
		return n
	}
	if n := asked(); n != 20 {
		t.Errorf("new: asked in %d of 20 ticks", n)
	}
	h.active.Store("bx_1", time.Now().Add(-histQuiet))
	if n := asked(); n != 4 {
		t.Errorf("quiet: asked in %d of 20 ticks", n)
	}
	h.active.Store("bx_1", time.Now())
	if n := asked(); n != 20 {
		t.Errorf("after a call: asked in %d of 20 ticks", n)
	}
}
