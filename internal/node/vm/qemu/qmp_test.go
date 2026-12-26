package qemu

import (
	"context"
	"net"
	"testing"
	"time"
)

// QEMU greets late while it pins the RAM for a GPU: the start's own time counts.
func TestQMPGreetingHasTheTimeOfTheStart(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	if _, err := startQMP(ctx, a, true); err == nil || time.Since(t0) > 3*time.Second {
		t.Fatalf("no greeting: %v after %s", err, time.Since(t0))
	}
}
