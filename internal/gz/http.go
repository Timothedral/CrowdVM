package gz

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"hash/crc32"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Handler packs JSON answers and NDJSON streams for clients that read gzip.
func Handler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPost || r.Header.Get("Upgrade") != "" || !Accepted(r.Header) {
			h.ServeHTTP(w, r)
			return
		}
		p := &answer{ResponseWriter: w}
		h.ServeHTTP(p, r)
		p.start(nil)
		if p.zw != nil {
			p.zw.close()
		}
	})
}

// answer holds the status back until the first bytes tell whether to pack: a
// stream always, JSON from MinSize on.
type answer struct {
	http.ResponseWriter
	status  int
	started bool
	zw      *stream
}

func (a *answer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

func (a *answer) WriteHeader(status int) {
	if status < 200 {
		a.ResponseWriter.WriteHeader(status)
	} else if a.status == 0 {
		a.status = status
	}
}

func (a *answer) start(first []byte) {
	if a.started {
		return
	}
	a.started = true
	h := a.Header()
	ct := h.Get("Content-Type")
	ndjson := strings.HasPrefix(ct, "application/x-ndjson")
	if h.Get("Content-Encoding") == "" && h.Get("Content-Length") == "" &&
		(ndjson || strings.HasPrefix(ct, "application/json") && len(first) >= MinSize) {
		h.Set("Content-Encoding", "gzip")
		h.Add("Vary", "Accept-Encoding")
		a.zw = &stream{w: a.ResponseWriter, level: tight}
	}
	if a.status != 0 {
		a.ResponseWriter.WriteHeader(a.status)
	}
	if a.zw != nil {
		a.zw.open()
	}
}

func (a *answer) Write(b []byte) (int, error) {
	a.start(b)
	if a.zw != nil {
		return a.zw.Write(b)
	}
	return a.ResponseWriter.Write(b)
}

// Flush sends what was written so far, so a stream loses no time to packing.
func (a *answer) Flush() {
	a.start(nil)
	if a.zw != nil {
		_ = a.zw.Flush()
	}
	_ = http.NewResponseController(a.ResponseWriter).Flush()
}

// stream is a gzip.Writer that packs harder while its reader is what holds it
// up, and faster while packing is.
type stream struct {
	w              io.Writer
	fw             *flate.Writer
	level          int
	sum, n         uint32
	round          int           // bytes since the level was last looked at
	total, writing time.Duration // spent on them, and the part of w in it
}

func (s *stream) open() {
	_, _ = s.w.Write(head)
	s.fw, _ = flate.NewWriter(timed{s}, s.level)
}

// timed is s.w with a clock.
type timed struct{ s *stream }

func (t timed) Write(b []byte) (int, error) {
	start := time.Now()
	n, err := t.s.w.Write(b)
	t.s.writing += time.Since(start)
	return n, err
}

func (s *stream) Write(b []byte) (int, error) {
	n, err := s.busy(func() (int, error) { return s.fw.Write(b) })
	s.sum = crc32.Update(s.sum, crc32.IEEETable, b[:n])
	s.n += uint32(n)
	if s.round += n; err != nil || s.round < block {
		return n, err
	}
	level := flate.BestSpeed
	if s.writing > s.total/2 {
		level = tight
	}
	if level != s.level {
		err = s.Flush() // ends on a byte: another writer may go on
		s.level = level
		s.fw, _ = flate.NewWriter(timed{s}, level)
	}
	s.round, s.total, s.writing = 0, 0, 0
	return n, err
}

// busy counts what f takes. Most of the packing happens in Flush.
func (s *stream) busy(f func() (int, error)) (int, error) {
	start := time.Now()
	defer func() { s.total += time.Since(start) }()
	return f()
}

func (s *stream) Flush() error {
	_, err := s.busy(func() (int, error) { return 0, s.fw.Flush() })
	return err
}

func (s *stream) close() {
	if s.fw.Close() == nil {
		_, _ = s.w.Write(binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, s.sum), s.n))
	}
}

// Headers of GET /files/raw: the plain size of the answer, and the version of
// the file, which a client names to go on after a cut.
const (
	SizeHeader = "X-Crowdvm-Size"
	TagHeader  = "X-Crowdvm-Tag"
)

// Reader unpacks r in a goroutine of its own, next to whatever the caller does
// with the data, until it is closed (which closes r) or read to its end.
func Reader(r io.ReadCloser) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		zr, err := gzip.NewReader(bufio.NewReaderSize(r, 128<<10))
		if err == nil {
			_, err = io.Copy(pw, zr)
		} else if err == io.EOF {
			err = io.ErrUnexpectedEOF // not even a header
		}
		pw.CloseWithError(err)
	}()
	return reader{pr, r}
}

type reader struct {
	*io.PipeReader
	src io.Closer
}

func (r reader) Close() error {
	r.PipeReader.Close()
	return r.src.Close()
}

// SumBlock is the unit in which copies of a file are compared.
const SumBlock = 1 << 20

// Sums returns the SHA-256 of each SumBlock of the first size bytes of r, one
// after the other.
func Sums(r io.ReaderAt, size int64) ([]byte, error) {
	n := (size + SumBlock - 1) / SumBlock
	sums := make([]byte, n*sha256.Size)
	workers := int64(min(4, runtime.GOMAXPROCS(0)))
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			b := make([]byte, SumBlock)
			for i := w; i < n && errs[w] == nil; i += workers {
				k := min(SumBlock, size-i*SumBlock)
				if _, err := io.ReadFull(io.NewSectionReader(r, i*SumBlock, k), b[:k]); err != nil {
					errs[w] = err
				}
				s := sha256.Sum256(b[:k])
				copy(sums[i*sha256.Size:], s[:])
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return sums, nil
}
