// Package gz packs bulk transfers between the CLI and sandboxes. The guest and
// the CLI do the work; the server and the node pass the bytes on.
package gz

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"hash/crc32"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// MinSize: below it packing saves no packet.
	MinSize = 1 << 10
	block   = 1 << 20
)

// head is a gzip header that says nothing.
var head = []byte{0x1f, 0x8b, 8, 0, 0, 0, 0, 0, 0, 255}

// Accepted reports whether the sender of h reads gzip.
func Accepted(h http.Header) bool {
	for _, v := range strings.Split(strings.Join(h.Values("Accept-Encoding"), ","), ",") {
		name, q, _ := strings.Cut(strings.ReplaceAll(v, " ", ""), ";")
		if strings.EqualFold(name, "gzip") {
			return strings.Trim(strings.TrimPrefix(strings.ToLower(q), "q="), "0.") != "" || q == ""
		}
	}
	return false
}

// tight finds what BestSpeed misses altogether, such as hex dumps.
const tight = 6

// Shrinks reports whether packing b saves at least a twentieth of it.
func Shrinks(b []byte) bool {
	c := &chunk{plain: b, level: tight}
	c.pack()
	return c.packed.Len() < len(b)-len(b)/20
}

// chunk is a block of the stream, packed for itself: it refers to nothing
// before it and ends on a byte, so blocks packed side by side join up.
type chunk struct {
	plain  []byte
	packed bytes.Buffer
	level  int
	done   chan struct{}
}

var writers [flate.BestCompression + 1]sync.Pool // of *flate.Writer, by level

func (c *chunk) pack() {
	w, _ := writers[c.level].Get().(*flate.Writer)
	if w == nil {
		w, _ = flate.NewWriter(&c.packed, c.level)
	} else {
		w.Reset(&c.packed)
	}
	_, _ = w.Write(c.plain) // a bytes.Buffer takes everything
	_ = w.Flush()
	writers[c.level].Put(w)
}

var chunks = sync.Pool{New: func() any { return &chunk{plain: make([]byte, block)} }}

// Copy writes all of r to w as one gzip stream and returns how much it read.
// Data that does not shrink costs next to nothing: flate stores it.
//
// It packs harder while the link is what holds it up, faster while packing is,
// and not at all where the link beats packing (or unpacking, at the other end).
func Copy(w io.Writer, r io.Reader) (int64, error) {
	var level atomic.Int32
	level.Store(tight)
	queue := make(chan *chunk, min(4, runtime.GOMAXPROCS(0)))
	stop := make(chan struct{})
	var n int64 // these three are the reader's until queue is closed
	var sum uint32
	var readErr error
	go func() {
		defer close(queue)
		// Small blocks first: the link need not wait for a whole one.
		for size := block / 4; readErr == nil; size = min(2*size, block) {
			c := chunks.Get().(*chunk)
			var k int
			k, readErr = fill(r, c.plain[:size])
			if k == 0 {
				return
			}
			c.plain, c.level, c.done = c.plain[:k], int(level.Load()), make(chan struct{})
			c.packed.Reset()
			sum = crc32.Update(sum, crc32.IEEETable, c.plain)
			n += int64(k)
			go func() { c.pack(); close(c.done) }()
			select {
			case queue <- c:
			case <-stop:
				return
			}
		}
	}()
	defer func() { // r is the caller's again
		close(stop)
		for range queue {
		}
	}()
	if _, err := w.Write(head); err != nil {
		return 0, err
	}
	p, ahead, mode := pace{start: time.Now()}, 0, int32(tight)
	for c := range queue {
		select {
		case <-c.done:
			ahead = max(ahead, 0) + 1 // packed before the link took the last one
		default:
			ahead = min(ahead, 0) - 1
			<-c.done
		}
		if _, err := w.Write(c.packed.Bytes()); err != nil {
			return 0, err
		}
		switch ahead {
		case 4:
			mode = tight
		case -6:
			mode = flate.BestSpeed
		}
		if p.sent(len(c.plain), c.packed.Len(), time.Now()); p.store {
			level.Store(flate.NoCompression)
		} else {
			level.Store(mode)
		}
		chunks.Put(c)
	}
	if readErr != io.EOF {
		return n, readErr
	}
	end := []byte{1, 0, 0, 255, 255} // an empty last block
	end = binary.LittleEndian.AppendUint32(end, sum)
	end = binary.LittleEndian.AppendUint32(end, uint32(n))
	_, err := w.Write(end)
	return n, err
}

// fill is io.ReadFull that keeps r's own error: a source that was cut must not
// look like one that ended.
func fill(r io.Reader, b []byte) (n int, err error) {
	for n < len(b) && err == nil {
		var k int
		k, err = r.Read(b[n:])
		n += k
	}
	return n, err
}

// pace finds out whether a fast link carries more when nothing is packed. A
// slow link never gets there: it pays for no trial.
type pace struct {
	store       bool
	start       time.Time
	plain, wire int64
	before      float64 // plain bytes/s in the other mode, while trying this one
	wait, next  int     // windows until the next trial
}

const (
	window   = 16 << 20 // on the wire; more than the buffers on the way hold
	fastLink = 15e6     // bytes/s
)

func (p *pace) sent(plain, wire int, now time.Time) {
	p.plain += int64(plain)
	p.wire += int64(wire)
	if p.wire < window {
		return
	}
	sec := max(now.Sub(p.start).Seconds(), 1e-9)
	rate, fast := float64(p.plain)/sec, float64(p.wire)/sec > fastLink
	p.start, p.plain, p.wire = now, 0, 0
	switch {
	case !fast:
		p.store, p.before = false, 0
	case p.before > 0:
		if rate < p.before*1.05 {
			p.store = !p.store
		}
		p.before, p.next = 0, max(4, 2*p.next)
		p.wait = p.next
	case p.wait > 0:
		p.wait--
	default:
		p.before, p.store = rate, !p.store
	}
}
