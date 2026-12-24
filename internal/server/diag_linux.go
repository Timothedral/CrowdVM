package server

import (
	"os"
	"strconv"
	"strings"
)

// nicBytes adds up what this machine's real network cards received and sent.
// Tunnels and bridges have no device; a container without the host's network
// sees none.
func nicBytes() (n [2]int64, ok bool) {
	b, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return n, false
	}
	for _, l := range strings.Split(string(b), "\n") {
		name, rest, found := strings.Cut(l, ":")
		f := strings.Fields(rest)
		if name = strings.TrimSpace(name); !found || len(f) < 9 {
			continue
		}
		if _, err := os.Stat("/sys/class/net/" + name + "/device"); err != nil {
			continue
		}
		in, _ := strconv.ParseInt(f[0], 10, 64)
		out, _ := strconv.ParseInt(f[8], 10, 64)
		n[0], n[1], ok = n[0]+in, n[1]+out, true
	}
	return n, ok
}

// selfUse is this process's CPU time in seconds and its memory in bytes.
func selfUse() (cpu float64, rss int64) {
	b, _ := os.ReadFile("/proc/self/stat")
	i := strings.LastIndexByte(string(b), ')')
	if f := strings.Fields(string(b[i+1:])); len(f) > 21 {
		user, _ := strconv.ParseFloat(f[11], 64)
		sys, _ := strconv.ParseFloat(f[12], 64)
		pages, _ := strconv.ParseInt(f[21], 10, 64)
		return (user + sys) / 100, pages * int64(os.Getpagesize()) // USER_HZ is 100
	}
	return 0, 0
}
