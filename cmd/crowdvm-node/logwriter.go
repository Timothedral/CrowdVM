package main

import (
	"io"
	"log/slog"
	"sync/atomic"
	"time"
)

// logWriter queues the daemon's log lines and writes them from one
// goroutine, so logging never blocks: when stderr is a pipe to a journald
// stuck on a stalled disk, a full pipe would otherwise hold up every
// goroutine that logs, the heartbeat among them. Lines that do not fit in
// the queue are dropped and counted in a line written once it drains.
type logWriter struct {
	q       chan logEntry
	dropped atomic.Int64
}

type logEntry struct {
	line []byte
	done chan struct{} // Flush marker
}

func newLogWriter(w io.Writer, lines int) *logWriter {
	l := &logWriter{q: make(chan logEntry, lines)}
	go l.drain(w)
	return l
}

// Write takes one line (slog handlers write a record at a time).
func (l *logWriter) Write(p []byte) (int, error) {
	select {
	case l.q <- logEntry{line: append([]byte(nil), p...)}:
	default:
		l.dropped.Add(1)
	}
	return len(p), nil
}

func (l *logWriter) drain(w io.Writer) {
	for e := range l.q {
		if e.done != nil {
			close(e.done)
			continue
		}
		_, _ = w.Write(e.line)
		if n := l.dropped.Swap(0); n > 0 {
			slog.New(slog.NewTextHandler(w, nil)).Warn("log output blocked, lines dropped", "lines", n)
		}
	}
}

// Flush waits up to timeout for the queued lines to be written.
func (l *logWriter) Flush(timeout time.Duration) {
	done := make(chan struct{})
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case l.q <- logEntry{done: done}:
	case <-t.C:
		return
	}
	select {
	case <-done:
	case <-t.C:
	}
}
