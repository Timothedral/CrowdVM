package main

import (
	"bytes"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// stuckWriter blocks every write until release is closed, like a pipe to
// a journald that waits on a stalled disk.
type stuckWriter struct {
	release chan struct{}
	mu      sync.Mutex
	buf     bytes.Buffer
}

func (w *stuckWriter) Write(p []byte) (int, error) {
	<-w.release
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// Issue 26: logging must not block the daemon when its output does; lines
// that do not fit are dropped and counted.
func TestLogWriterDropsInsteadOfBlocking(t *testing.T) {
	w := &stuckWriter{release: make(chan struct{})}
	lw := newLogWriter(w, 2)
	log := slog.New(slog.NewTextHandler(lw, nil))
	done := make(chan struct{})
	go func() {
		for i := range 10 {
			log.Warn("heartbeat failed", "i", i)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("logging blocked on its output")
	}
	close(w.release)
	lw.Flush(3 * time.Second)

	w.mu.Lock()
	out := w.buf.String()
	w.mu.Unlock()
	m := regexp.MustCompile(`msg="log output blocked, lines dropped" lines=(\d+)`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no drop report in:\n%s", out)
	}
	dropped, _ := strconv.Atoi(m[1])
	if kept := strings.Count(out, "heartbeat failed"); kept+dropped != 10 || kept < 2 {
		t.Fatalf("%d lines kept, %d reported dropped, of 10:\n%s", kept, dropped, out)
	}
}
