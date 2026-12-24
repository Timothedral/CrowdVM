package gz

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func noise(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(b)
	return b
}

func TestCopy(t *testing.T) {
	text := []byte(strings.Repeat("all work and no play makes a dull sandbox\n", 80_000)) // 3.2 MiB
	for name, in := range map[string][]byte{"empty": {}, "one byte": {7}, "one block": text[:block], "text": text,
		"noise": noise(3<<20 + 5), "mixed": append(noise(block+9), text...)} {
		var out bytes.Buffer
		n, err := Copy(&out, iotest.HalfReader(bytes.NewReader(in)))
		if err != nil || n != int64(len(in)) {
			t.Fatalf("%s: %d %v", name, n, err)
		}
		if size := out.Len(); size > len(in)+len(in)/1000+64 {
			t.Errorf("%s: %d bytes became %d", name, len(in), size)
		}
		zr, err := gzip.NewReader(&out)
		if err != nil {
			t.Fatal(name, err)
		}
		got, err := io.ReadAll(zr) // checks length and checksum too
		if err != nil || !bytes.Equal(got, in) {
			t.Errorf("%s: %d bytes back, %v", name, len(got), err)
		}
	}
	if !Shrinks(text) || Shrinks(noise(block)) {
		t.Error("Shrinks")
	}
}

type failing struct{ left int }

func (f *failing) Write(p []byte) (int, error) {
	if f.left -= len(p); f.left < 0 {
		return 0, errors.New("gone")
	}
	return len(p), nil
}

// A source or a reader that breaks off must not leave a stream that looks whole.
func TestCopyErrors(t *testing.T) {
	in := noise(12 << 20)
	var out bytes.Buffer
	if _, err := Copy(&out, io.MultiReader(bytes.NewReader(in[:block+1]), iotest.ErrReader(io.ErrUnexpectedEOF))); err != io.ErrUnexpectedEOF {
		t.Errorf("cut source: %v", err)
	}
	if zr, err := gzip.NewReader(&out); err != nil {
		t.Error(err)
	} else if _, err := io.ReadAll(zr); err == nil {
		t.Error("a cut source gave a whole stream")
	}
	if _, err := Copy(&failing{left: 2 << 20}, bytes.NewReader(in)); err == nil || err.Error() != "gone" {
		t.Errorf("reader gone: %v", err)
	}
}

func TestAccepted(t *testing.T) {
	for v, want := range map[string]bool{"": false, "gzip": true, "br, GZIP;q=0.5": true, "gzip;q=0": false, "gzip; q=0.0": false,
		"identity": false, "identity;q=1, *;q=0": false, "gzip, deflate": true} {
		if got := Accepted(http.Header{"Accept-Encoding": {v}}); got != want {
			t.Errorf("%q: %v", v, got)
		}
	}
}

// run sends windows over a link of wire bytes/s with an encoder (or decoder)
// that handles plain bytes/s, and returns how many went unpacked.
func run(p *pace, windows int, link, codec float64, now *time.Time) (stored int) {
	for range windows {
		plain, rate := float64(window)*3, codec
		if p.store {
			stored++
			plain, rate = window, 1e12
		}
		*now = now.Add(time.Duration(max(window/link, plain/rate) * 1e9))
		p.sent(int(plain), window, *now)
	}
	return stored
}

func TestPace(t *testing.T) {
	now := time.Now()
	p := pace{start: now}
	if n := run(&p, 100, 5e6, 150e6, &now); n != 0 {
		t.Errorf("slow link: %d windows went unpacked", n)
	}
	if n := run(&p, 100, 118e6, 60e6, &now); n < 80 {
		t.Errorf("slow codec on a fast link: only %d of 100 windows unpacked", n)
	}
	if run(&p, 1, 5e6, 60e6, &now); p.store {
		t.Error("the link got slow and data still goes unpacked")
	}
	p = pace{start: now}
	if n := run(&p, 100, 118e6, 300e6, &now); n > 6 {
		t.Errorf("fast codec: %d of 100 windows unpacked", n)
	}
}

// slowly books link time on the stream's clock instead of taking it, so that a
// busy machine changes nothing.
type slowly struct {
	bytes.Buffer
	s    *stream
	link time.Duration // per write
}

func (w *slowly) Write(b []byte) (int, error) {
	w.s.writing += w.link
	w.s.total += w.link
	return w.Buffer.Write(b)
}

// A stream stays one gzip member when it changes the level, and packs harder
// for a slow reader.
func TestStreamLevels(t *testing.T) {
	in := noise(3 << 20)
	for i := range in {
		in[i] = "0123456789abcdef"[in[i]&15] // BestSpeed does not shrink these
	}
	size := map[time.Duration]int{}
	for _, d := range []time.Duration{0, time.Hour} {
		w := &slowly{link: d}
		s := &stream{w: w, level: tight}
		w.s = s
		s.open()
		for p := in; len(p) > 0; p = p[64<<10:] {
			if _, err := s.Write(p[:64<<10]); err != nil {
				t.Fatal(err)
			}
			_ = s.Flush()
		}
		s.close()
		size[d] = w.Len()
		zr, err := gzip.NewReader(&w.Buffer)
		if err != nil {
			t.Fatal(err)
		}
		zr.Multistream(false)
		if got, err := io.ReadAll(zr); err != nil || !bytes.Equal(got, in) || w.Len() != 0 {
			t.Errorf("%s: %d bytes back, %v, %d left over", d, len(got), err, w.Len())
		}
	}
	if slow := size[time.Hour]; slow > len(in)*6/10 || size[0] <= slow {
		t.Errorf("sizes %v", size)
	}
}
