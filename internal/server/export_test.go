package server

import "time"

// SetDiagMinute lets tests get a line after n seconds.
func SetDiagMinute(n int) { diagMinute = n }

func SetTaskKeep(d time.Duration) (restore func()) {
	old := taskKeep
	taskKeep = d
	return func() { taskKeep = old }
}
