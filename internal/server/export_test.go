package server

import "time"

// SetDiagMinute lets tests get a line after n seconds.
func SetDiagMinute(n int) { diagMinute = n }

func SetTaskKeep(d time.Duration) (restore func()) {
	old := taskKeep
	taskKeep = d
	return func() { taskKeep = old }
}

// ExpireTasks makes the time of all places run out.
func (s *Server) ExpireTasks() {
	s.places.mu.Lock()
	defer s.places.mu.Unlock()
	for id, p := range s.places.m {
		p.until = time.Time{}
		s.places.m[id] = p
	}
}

// ForgetTasks is a restart of the server some time ago, as tasks see it.
func (s *Server) ForgetTasks(ago time.Duration) {
	s.places.mu.Lock()
	defer s.places.mu.Unlock()
	s.places.m, s.places.gone, s.places.since = map[string]taskPlace{}, map[string]time.Time{}, time.Now()
	if ago > 0 {
		s.places.since = s.places.since.Add(-ago)
	}
}

// SampleStats is one pass of the statistics sampler.
func (s *Server) SampleStats(now time.Time) { s.sampleStats(now) }
