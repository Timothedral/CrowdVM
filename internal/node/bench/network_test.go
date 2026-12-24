package bench

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/crowdvm/crowdvm/internal/mux"
)

// slowConn is a TCP connection of a 20 MB/s link: what is written waits in the
// kernel's send buffer (here 128 writes of up to 64 KiB) for its turn.
type slowConn struct {
	net.Conn
	queue chan []byte
}

func slow(c net.Conn) slowConn {
	s := slowConn{c, make(chan []byte, 128)}
	go func() {
		for p := range s.queue {
			time.Sleep(time.Duration(len(p)) * time.Second / 20e6)
			if _, err := c.Write(p); err != nil {
				return
			}
		}
	}()
	return s
}

func (c slowConn) Write(p []byte) (int, error) {
	c.queue <- bytes.Clone(p)
	return len(p), nil
}

// Over a session on a link that is slow in one direction only, the rest of the
// download must not count against the upload.
func TestNetworkUploadAfterDownload(t *testing.T) {
	a, b := net.Pipe()
	server, err := yamux.Server(mux.OneWrite(slow(a)), mux.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	node, err := yamux.Client(b, mux.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	m := http.NewServeMux()
	m.HandleFunc("GET /node/v1/bench/download", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.ParseInt(r.URL.Query().Get("bytes"), 10, 64)
		for buf := make([]byte, 64<<10); n > 0 && r.Context().Err() == nil; n -= int64(len(buf)) {
			if _, err := w.Write(buf[:min(n, int64(len(buf)))]); err != nil {
				return
			}
		}
	})
	m.HandleFunc("POST /node/v1/bench/upload", func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body) })
	go mux.Serve(server, m)
	r, err := Network(t.Context(), mux.Client(node), "http://server", nil, "127.0.0.1", 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("down %.0f, up %.0f Mbit/s", r.DownMbps, r.UpMbps)
	if r.DownMbps > 400 || r.UpMbps < 2*r.DownMbps {
		t.Errorf("down %.0f, up %.0f Mbit/s: want about 160 down and far more up", r.DownMbps, r.UpMbps)
	}
}
