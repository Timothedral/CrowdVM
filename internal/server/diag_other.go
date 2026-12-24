//go:build !linux

package server

func nicBytes() (n [2]int64, ok bool)   { return n, false }
func selfUse() (cpu float64, rss int64) { return 0, 0 }
