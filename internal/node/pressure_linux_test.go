package node

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A drive that takes no writes (a FIFO nobody reads) holds up neither the
// one who adds lines nor, once it works again, the lines.
func TestPressureFileStalled(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pressure.tsv")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
	add, stop := pressureFile(p, 1<<20, slog.New(slog.NewTextHandler(io.Discard, nil)))
	done := make(chan struct{})
	go func() {
		for range 500 { // more than it keeps
			add("line\n")
		}
		stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("adding a line waits for the drive")
	}
	f, err := os.OpenFile(p, os.O_RDWR, 0) // the drive works again
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.SetReadDeadline(time.Now().Add(time.Second))
	b, _ := io.ReadAll(f)
	got := strings.Count(string(b), "line\n")
	if got < 60 || got > 61 {
		t.Errorf("%d lines arrived, want the 60 it keeps, and one being written", got)
	}
}

func TestLinuxCounters(t *testing.T) {
	for t0 := time.Now(); time.Since(t0) < 20*time.Millisecond; {
	}
	var run uint64
	for _, v := range threadTimes(os.Getpid()) {
		run += v.run
	}
	if run == 0 || len(threadTimes(0)) > 0 {
		t.Errorf("this process ran %d ns; pid 0 has %v", run, threadTimes(0))
	}
	if m := cpuMHz(); m < 0 || m > 10000 {
		t.Errorf("%v MHz", m)
	}
	t.Logf("%.0f MHz", cpuMHz())
}

func BenchmarkCPUMHz(b *testing.B) {
	for b.Loop() {
		cpuMHz()
	}
}
