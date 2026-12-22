package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
)

// A request may start a task at the very moment Close sees the last one end.
// With a WaitGroup that panicked ("WaitGroup is reused before previous Wait has
// returned") or let the task run on a closed database.
func TestTasksStartedDuringClose(t *testing.T) {
	for range 3000 {
		s := &Server{ctx: context.Background()}
		s.taskEnd = sync.NewCond(&s.taskMu)
		var closed atomic.Bool
		var late atomic.Int32
		var starters sync.WaitGroup
		for range 8 {
			starters.Go(func() {
				for range 4 {
					s.Go(func(context.Context) {
						if closed.Load() {
							late.Add(1)
						}
					})
				}
			})
		}
		s.waitTasks()
		closed.Store(true)
		starters.Wait()
		s.waitTasks()
		if n := late.Load(); n > 0 {
			t.Fatalf("%d tasks ran after the wait ended", n)
		}
	}
}
