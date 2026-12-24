package qemu

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"testing"
)

// simChain runs a compaction policy over a disk of 1 MiB blocks: each write
// is one snapshot. It returns what the server received, what its current chain
// takes there and the deepest chain.
func simChain(writes []map[int]bool, pick func(levels []int, sizes []int64, overlay int64, live func(int) int64) (int, int)) (sent, stored int64, depth int) {
	type lay struct {
		level  int
		blocks map[int]bool // true: data, false: deleted
	}
	size := func(l lay) (n int64) {
		for _, data := range l.blocks {
			if data {
				n += 1 << 20
			}
		}
		return n
	}
	var chain []lay // top first
	for _, w := range writes {
		levels, sizes := make([]int, len(chain)), make([]int64, len(chain))
		for i, l := range chain {
			levels[i], sizes[i] = l.level, size(l)
		}
		n, level := pick(levels, sizes, size(lay{blocks: w}), func(i int) (n int64) {
			for b, data := range chain[i].blocks {
				if !data {
					continue
				}
				hidden := false
				for _, up := range chain[:i] {
					if _, ok := up.blocks[b]; ok {
						hidden = true
						break
					}
				}
				if !hidden {
					n += 1 << 20
				}
			}
			return n
		})
		nl := lay{level, map[int]bool{}}
		for i := n - 1; i >= 0; i-- {
			for b, data := range chain[i].blocks {
				nl.blocks[b] = data
			}
		}
		for b, data := range w {
			nl.blocks[b] = data
		}
		sent += size(nl)
		chain = append([]lay{nl}, chain[n:]...)
		depth = max(depth, len(chain))
	}
	for _, l := range chain {
		stored += size(l)
	}
	return
}

// TestPickMergeSaves compares the bytes sent for typical sandboxes with those
// of merging by level alone.
func TestPickMergeSaves(t *testing.T) {
	span := func(from, n int, data bool) map[int]bool {
		m := map[int]bool{}
		for b := range n {
			m[from+b] = data
		}
		return m
	}
	// work: n snapshots after a first one of base MiB, each writing mib blocks
	// of a hot area on the same disk.
	work := func(base, n, mib, hot int) []map[int]bool {
		r := rand.New(rand.NewPCG(1, 2))
		out := []map[int]bool{span(0, base, true)}
		for range n {
			w := map[int]bool{}
			for len(w) < mib {
				w[r.IntN(hot)+base-hot/2] = true
			}
			out = append(out, w)
		}
		return out
	}
	cleaned := append([]map[int]bool{span(0, 8000, true), span(0, 7000, false)}, work(500, 14, 50, 400)...)
	for _, c := range []struct {
		name   string
		writes []map[int]bool
		save   float64 // at least this share of the bytes sent
	}{
		{"5 GB set up, 200 MB a day for a month", work(5000, 30, 200, 2000), 0.15},
		{"5 GB set up, 10 stops of 200 MB", work(5000, 10, 200, 2000), 0.35},
		{"20 GB set up, 100 snapshots of 300 MB", work(20000, 100, 300, 4000), 0.25},
		{"small layers only", work(100, 100, 20, 200), 0},
		{"7 of 8 GB deleted again", cleaned, 0},
	} {
		byLevel, stored0, depth0 := simChain(c.writes, func(l []int, s []int64, o int64, live func(int) int64) (int, int) {
			return pickMerge(l, make([]int64, len(s)), o, live, 4, 32) // no layer is big
		})
		sent, stored, depth := simChain(c.writes, func(l []int, s []int64, o int64, live func(int) int64) (int, int) {
			return pickMerge(l, s, o, live, 4, 32)
		})
		t.Logf("%-40s sent %6d -> %6d MiB, stored %6d -> %6d MiB, depth %2d -> %2d", c.name, byLevel>>20, sent>>20, stored0>>20, stored>>20, depth0, depth)
		if float64(sent) > float64(byLevel)*(1-c.save) {
			t.Errorf("%s: sent %d MiB, %d by level alone", c.name, sent>>20, byLevel>>20)
		}
		if stored > stored0*3/2 || depth > 20 {
			t.Errorf("%s: %d MiB stored (%d by level alone), %d layers", c.name, stored>>20, stored0>>20, depth)
		}
	}
}

// TestLiveBytes: what qemu-img says still shows of a layer.
func TestLiveBytes(t *testing.T) {
	needQemuIO(t)
	dir := t.TempDir()
	d, err := New(Options{DataDir: filepath.Join(dir, "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	back := filepath.Join(dir, "img.qcow2")
	qimg(t, "create", "-q", "-f", "qcow2", back, "64M")
	qio(t, back, "write 0 1M")
	for i, cmds := range [][]string{{"write 0 8M"}, {"write 0 2M", "write -z 2M 3M"}} {
		p := filepath.Join(dir, fmt.Sprintf("l%d.qcow2", i))
		qimg(t, "create", "-q", "-f", "qcow2", "-b", back, "-F", "qcow2", p)
		for _, c := range cmds {
			qio(t, p, c)
		}
		back = p
	}
	if got := d.store.liveBytes(back, 2); got[0] != 2<<20 || got[1] != 3<<20 {
		t.Fatalf("live %v", got)
	}
}
