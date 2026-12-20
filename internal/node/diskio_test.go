package node

import (
	"testing"
	"time"
)

// Times are since boot.
func TestIOSeriesDay(t *testing.T) {
	var s ioSeries
	if s.day() != nil {
		t.Fatal("no samples: nil")
	}
	// The first sample counts from the source's start (zero counters).
	now := time.Hour
	s.add(now, 0, 0, 100, 1000)
	if d := s.day(); d == nil || d.ReadBytes != 100 || d.WrittenBytes != 1000 || d.Seconds != 3600 {
		t.Fatalf("since boot: %+v", d)
	}
	// Samples every minute for two days at 1 MB/min written: the day
	// covers about 24 h, not more, with points about ioStep apart.
	wr := uint64(1000)
	for i := 0; i < 2*24*60; i++ {
		now += time.Minute
		wr += 1e6
		s.add(now, 0, 0, 100, wr)
		if d := s.day(); d.Seconds < int64(min(now, ioWindow)/time.Second) || d.Seconds > int64(now/time.Second) {
			t.Fatalf("at %v: span %d s", now, d.Seconds)
		}
	}
	d := s.day()
	if d.Seconds < 24*3600 || d.Seconds > 24*3600+int64(ioStep/time.Second) {
		t.Fatalf("span %d s", d.Seconds)
	}
	if want := uint64(d.Seconds/60) * 1e6; d.WrittenBytes != want || d.ReadBytes != 0 {
		t.Fatalf("written %d, want %d (read %d)", d.WrittenBytes, want, d.ReadBytes)
	}
	if n := len(s.pts); n > int(ioWindow/ioStep)+3 {
		t.Fatalf("%d points kept", n)
	}

	// A restarted process counts from zero again: the earlier one's bytes stay.
	var p ioSeries
	t0 := 10 * time.Hour
	p.add(t0+time.Hour, t0, 1, 0, 5e9)
	p.add(t0+time.Hour+time.Minute, t0, 1, 0, 5e9)
	t1 := t0 + 2*time.Hour // new process
	p.add(t1+time.Hour, t1, 2, 0, 1e9)
	if d := p.day(); d.WrittenBytes != 6e9 || d.Seconds != 3*3600 {
		t.Fatalf("across a restart: %+v", d)
	}
	// A counter that goes back counts from zero again too.
	p.add(t1+2*time.Hour, t1, 2, 0, 1)
	if d := p.day(); d.WrittenBytes != 6e9+1 {
		t.Fatalf("counter went back: %+v", d)
	}
}
