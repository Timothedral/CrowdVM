package cli

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crowdvm/crowdvm/internal/client"
)

// progress tells a person how far a copy got; a script sees nothing.
type progress struct {
	total int64
	n     atomic.Int64
	stop  chan struct{}
	done  sync.WaitGroup
}

func (a *App) progress(total int64) *progress {
	p := &progress{total: total, stop: make(chan struct{})}
	if a.jsonOut || !isTerminal(a.Err) {
		return p
	}
	p.done.Go(func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for shown := false; ; shown = true {
			select {
			case <-p.stop:
				if shown {
					fmt.Fprint(a.Err, "\r\x1b[K")
				}
				return
			case <-t.C:
				n := min(p.n.Load(), p.total) // a part sent again counts twice
				fmt.Fprintf(a.Err, "\r\x1b[K%d%% of %s", n*100/max(p.total, 1), humanBytes(p.total))
			}
		}
	})
	return p
}

func (p *progress) end() { close(p.stop); p.done.Wait() }

func (p *progress) reader(r io.Reader) io.Reader { return progressReader{r, p} }

type progressReader struct {
	io.Reader
	p *progress
}

func (r progressReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	r.p.n.Add(int64(n))
	return n, err
}

type progressBlob struct {
	client.Blob
	p *progress
}

func (b progressBlob) ReadAt(p []byte, off int64) (int, error) {
	n, err := b.Blob.ReadAt(p, off)
	b.p.n.Add(int64(n))
	return n, err
}
