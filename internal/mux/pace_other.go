//go:build !linux

package mux

func (p *pacedConn) apply(int, int) bool     { return false }
func (p *pacedConn) info() (pacedInfo, bool) { return pacedInfo{}, false }
