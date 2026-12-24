package guest

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/client"
	"github.com/crowdvm/crowdvm/internal/gz"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// relay stands for the server and the node: it passes calls of the public API
// on to the guest and counts the bytes. cut ends every answer after that many.
type relay struct {
	*httptest.Server
	up, down, calls atomic.Int64
	cut             atomic.Int64
	before          func(r *http.Request)
}

func newRelay(t *testing.T, e *env) (*relay, *client.Client) {
	r := &relay{}
	u, _ := url.Parse(e.srv.URL)
	rp := &httputil.ReverseProxy{FlushInterval: -1, Transport: &http.Transport{DisableCompression: true}, Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(u)
		pr.Out.URL.Path = "/v1/" + strings.TrimPrefix(pr.In.URL.Path, "/api/v1/sandboxes/bx_test/")
		pr.Out.Header.Set("Authorization", "Bearer "+testToken)
	}}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.before != nil {
			r.before(req)
		}
		r.calls.Add(1)
		req.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(req.Body, counter{&r.up}), req.Body}
		rp.ServeHTTP(&counted{ResponseWriter: w, r: r, cut: r.cut.Load()}, req)
	}))
	t.Cleanup(r.Close)
	return r, client.New(r.URL, "key")
}

type counter struct{ n *atomic.Int64 }

func (c counter) Write(b []byte) (int, error) { c.n.Add(int64(len(b))); return len(b), nil }

type counted struct {
	http.ResponseWriter
	r   *relay
	cut int64
	n   int64
}

func (c *counted) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *counted) Write(b []byte) (int, error) {
	if c.n += int64(len(b)); c.cut > 0 && c.n > c.cut {
		panic(http.ErrAbortHandler)
	}
	c.r.down.Add(int64(len(b)))
	return c.ResponseWriter.Write(b)
}

func testNoise(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{3}).Read(b)
	return b
}

// halfNoise shrinks to about half.
func halfNoise(n int) []byte {
	b := testNoise(n)
	for i := range b {
		b[i] = "0123456789abcdef"[b[i]&15]
	}
	return b
}

func fetch(t *testing.T, rc io.ReadCloser, err error) []byte {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTransferPacked(t *testing.T) {
	e := newEnv(t, proto.GuestConfig{})
	r, c := newRelay(t, e)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		data []byte
		most float64 // of the size, on the wire
	}{"text": {halfNoise(5<<20 + 3), 0.6}, "noise": {testNoise(5<<20 + 3), 1.01}, "small": {[]byte("hi"), 1}, "empty": {nil, 0}} {
		r.up.Store(0)
		r.down.Store(0)
		if err := c.Upload(ctx, "bx_test", "/home/user/"+name, bytes.NewReader(tc.data), 0); err != nil {
			t.Fatal(name, err)
		}
		if got, _ := os.ReadFile(filepath.Join(e.a.home, name)); !bytes.Equal(got, tc.data) {
			t.Fatalf("%s: stored %d bytes of %d", name, len(got), len(tc.data))
		}
		up := r.up.Load()
		r.down.Store(0)
		rc, err := c.Download(ctx, "bx_test", "/home/user/"+name)
		if got := fetch(t, rc, err); !bytes.Equal(got, tc.data) {
			t.Fatalf("%s: got %d bytes of %d", name, len(got), len(tc.data))
		}
		if most := int64(tc.most * float64(len(tc.data))); up > most || r.down.Load() > most {
			t.Errorf("%s: %d bytes took %d up and %d down", name, len(tc.data), up, r.down.Load())
		}
	}
	// Who does not ask for gzip, or asks for a Range, gets the plain bytes.
	want, _ := os.ReadFile(filepath.Join(e.a.home, "text"))
	for _, h := range []http.Header{{"Accept-Encoding": {"identity"}}, {"Accept-Encoding": {"gzip"}, "Range": {"bytes=5-9"}}} {
		req, _ := http.NewRequest("GET", e.srv.URL+"/v1/files/raw?path=text", nil)
		req.Header = h
		req.Header.Set("Authorization", "Bearer "+testToken)
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if h.Get("Range") != "" && string(b) != string(want[5:10]) || h.Get("Range") == "" && !bytes.Equal(b, want) || resp.Header.Get("Content-Encoding") != "" {
			t.Errorf("%v: %d, %d bytes, %v", h, resp.StatusCode, len(b), resp.Header)
		}
	}
	// Broken gzip must not replace the file.
	req, _ := http.NewRequest("PUT", e.srv.URL+"/v1/files/raw?path=text", strings.NewReader("no gzip"))
	req.Header = http.Header{"Authorization": {"Bearer " + testToken}, "Content-Encoding": {"gzip"}}
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 400 {
		t.Errorf("bad gzip: %v %v", resp, err)
	}
	if got, _ := os.ReadFile(filepath.Join(e.a.home, "text")); !bytes.Equal(got, want) {
		t.Error("bad gzip replaced the file")
	}
}

// A guest that does not say it unpacks gets the plain bytes, and one that
// stored the packed ones gets them again.
func TestUploadOlderGuest(t *testing.T) {
	for _, says := range []bool{false, true} {
		var stored []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if says {
				w.Header().Set("Accept-Encoding", "gzip")
			}
			if r.Method == "PUT" {
				stored, _ = io.ReadAll(r.Body)
			}
			ok(w, "x", map[string]any{"size": len(stored)})
		}))
		data := halfNoise(1 << 20)
		if err := client.New(srv.URL, "key").Upload(context.Background(), "bx_test", "/tmp/x", bytes.NewReader(data), 0); err != nil || !bytes.Equal(stored, data) {
			t.Errorf("says %v: %v, stored %d bytes", says, err, len(stored))
		}
		srv.Close()
	}
}

func TestDownloadResumes(t *testing.T) {
	e := newEnv(t, proto.GuestConfig{})
	r, c := newRelay(t, e)
	for name, data := range map[string][]byte{"text": halfNoise(9 << 20), "noise": testNoise(9 << 20)} {
		must(t, os.WriteFile(filepath.Join(e.a.home, name), data, 0o644))
		r.cut.Store(2<<20 + 77)
		r.down.Store(0)
		rc, err := c.Download(context.Background(), "bx_test", "/home/user/"+name)
		if got := fetch(t, rc, err); !bytes.Equal(got, data) {
			t.Fatalf("%s: got %d bytes", name, len(got))
		}
		if d := r.down.Load(); d > int64(len(data))*5/4 {
			t.Errorf("%s: %d bytes on the wire", name, d)
		}
	}
	// Changed after the cut: no mix of two versions.
	n := 0
	r.before = func(req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/raw") {
			if n++; n == 2 {
				_ = os.WriteFile(filepath.Join(e.a.home, "text"), halfNoise(9<<20+1), 0o644)
			}
		}
	}
	rc, err := c.Download(context.Background(), "bx_test", "/home/user/text")
	must(t, err)
	defer rc.Close()
	if _, err := io.ReadAll(rc); !client.IsCode(err, "file_changed") {
		t.Errorf("a file that changed: %v", err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestDownloadOver(t *testing.T) {
	e := newEnv(t, proto.GuestConfig{})
	r, c := newRelay(t, e)
	ctx := context.Background()
	v1 := testNoise(12<<20 + 100)
	edit := func(at ...int) []byte {
		b := bytes.Clone(v1)
		for _, i := range at {
			b[i] ^= 1
		}
		return b
	}
	for name, tc := range map[string]struct {
		now  []byte
		most int64 // on the wire
	}{
		"same":        {v1, 4 << 10},
		"two blocks":  {edit(5<<20, 11<<20+5), 2<<20 + 8<<10},
		"last bytes":  {edit(len(v1) - 1), 8 << 10},
		"grown":       {append(bytes.Clone(v1), v1[:3<<20]...), 4<<20 + 8<<10},
		"shrunk":      {v1[:7<<20+1], 8 << 10},
		"other start": {edit(0), 12<<20 + 32<<10},
	} {
		must(t, os.WriteFile(filepath.Join(e.a.home, "f"), tc.now, 0o644))
		r.down.Store(0)
		rc, reused, err := c.DownloadOver(ctx, "bx_test", "/home/user/f", bytes.NewReader(v1))
		if got := fetch(t, rc, err); !bytes.Equal(got, tc.now) {
			t.Fatalf("%s: got %d bytes, want %d", name, len(got), len(tc.now))
		}
		if d := r.down.Load(); d > tc.most {
			t.Errorf("%s: %d bytes on the wire, %d reused", name, d, reused)
		}
		if same := c.SameFile(ctx, "bx_test", "/home/user/f", bytes.NewReader(v1)); same != (name == "same") {
			t.Errorf("%s: SameFile %v", name, same)
		}
	}
	if _, _, err := c.DownloadOver(ctx, "bx_test", "/home/user/none", bytes.NewReader(v1)); !client.IsCode(err, "file_not_found") {
		t.Errorf("no such file: %v", err)
	}
}

// Frames arrive when they are sent, packed or not, and output shrinks.
func TestStreamPacked(t *testing.T) {
	e := newEnv(t, proto.GuestConfig{})
	r, c := newRelay(t, e)
	ctx := context.Background()
	st, err := c.StartCommand(ctx, "bx_test", client.CommandRequest{Command: "echo first; sleep 2; seq 200000"})
	must(t, err)
	r.down.Store(0)
	s, err := c.AttachCommand(ctx, "bx_test", st.ProcessID, 0, 0)
	must(t, err)
	defer s.Close()
	start, size := time.Now(), 0
	for {
		f, err := s.Recv()
		must(t, err)
		if size += len(f.Data); f.Data == "first\n" && time.Since(start) > 1500*time.Millisecond {
			t.Errorf("the first line took %s", time.Since(start))
		}
		if f.Type == "exit" {
			break
		}
	}
	if size != 1288895+6 || r.down.Load() > int64(size)/2 {
		t.Errorf("%d bytes of output took %d", size, r.down.Load())
	}
}

func TestAnswerPacked(t *testing.T) {
	e := newEnv(t, proto.GuestConfig{})
	must(t, os.WriteFile(filepath.Join(e.a.home, "f"), halfNoise(100_000), 0o644))
	for path, want := range map[string]string{"/v1/files?path=f": "gzip", "/v1/files/info?path=f": "", "/v1/files?path=none": ""} {
		req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
		req.Header = http.Header{"Authorization": {"Bearer " + testToken}, "Accept-Encoding": {"gzip"}}
		resp, err := http.DefaultTransport.RoundTrip(req)
		must(t, err)
		var body io.Reader = bufio.NewReader(resp.Body)
		if want != "" {
			body, err = gzip.NewReader(body)
			must(t, err)
		}
		b, err := io.ReadAll(body)
		resp.Body.Close()
		if got := resp.Header.Get("Content-Encoding"); got != want || err != nil || !bytes.HasPrefix(b, []byte("{")) || (resp.StatusCode == 404) != strings.Contains(path, "none") {
			t.Errorf("%s: %d %q %v %.60s", path, resp.StatusCode, got, err, b)
		}
	}
	if gz.MinSize > 1400 {
		t.Error("an answer of one packet gains nothing")
	}
}
