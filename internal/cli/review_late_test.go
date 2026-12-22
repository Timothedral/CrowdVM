//go:build linux

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func (r *onePush) stateFile() string {
	r.t.Helper()
	l, _ := filepath.Glob(filepath.Join(r.homes[r.id], ".crowdvm/push/*"))
	for _, f := range l {
		if !strings.HasSuffix(f, ".lock") {
			return f
		}
	}
	return ""
}

// This computer's clock was set back after a push.
func TestPushAfterClockSetBack(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "x", "1", "y", "1")
	r.push()
	b, _ := os.ReadFile(r.stateFile())
	var st map[string]any
	if json.Unmarshal(b, &st) != nil {
		t.Fatal("no state")
	}
	st["at"] = time.Now().Add(time.Hour).UnixNano()
	b, _ = json.Marshal(st)
	os.WriteFile(r.stateFile(), b, 0o644)
	var calls atomic.Int64
	r.intercept(func(w http.ResponseWriter, q *http.Request, next http.Handler) { calls.Add(1); next.ServeHTTP(w, q) })
	sh(t, r.src, "rm x; echo 2 > y")
	code, errs := r.push()
	if n := names(t, r.dst); code != 0 || n != ".gitignore f y" {
		t.Errorf("exit %d, files %q after %d requests; said %s", code, n, calls.Load(), errs)
	}
}

// The first push of a folder is killed and starts in the sandbox after the next.
func TestFirstPushKilledStartsLate(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "two", "1")
	var n atomic.Int64
	late, hit := make(chan func(), 1), make(chan struct{})
	r.intercept(func(w http.ResponseWriter, q *http.Request, next http.Handler) {
		b, _ := io.ReadAll(q.Body)
		q2 := q.Clone(context.Background())
		q2.Body = io.NopCloser(bytes.NewReader(b))
		if q.Method == "POST" && bytes.Contains(b, []byte("cat ")) && bytes.Contains(b, []byte("crowdvm push")) && n.Add(1) == 1 {
			late <- func() { next.ServeHTTP(&sink{h: http.Header{}}, q2) }
			close(hit)
			<-q.Context().Done()
			return
		}
		next.ServeHTTP(w, q2)
	})
	c := r.child()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-hit:
	case <-time.After(20 * time.Second):
		t.Fatal("no upload seen")
	}
	c.Process.Kill()
	c.Wait()
	put(t, r.src, "two", "3")
	if code, errs := r.push(); code != 0 {
		t.Fatal(errs)
	}
	go (<-late)()
	time.Sleep(3 * time.Second)
	if b, _ := os.ReadFile(filepath.Join(r.dst, "two")); strings.TrimSpace(string(b)) != "3" {
		t.Errorf("the old file is back: %q", b)
	}
}

// Nothing changed, and the state cannot be written (full disk): what was
// pushed stays known.
func TestPushKeepsRecordOnFullDisk(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "x", "1")
	r.push()
	time.Sleep(50 * time.Millisecond)
	r.push()
	r.fix = func(c string) string {
		return strings.Replace(c, "exec(zlib", "import resource,signal;signal.signal(signal.SIGXFSZ,signal.SIG_IGN);resource.setrlimit(resource.RLIMIT_FSIZE,(10,10));exec(zlib", 1)
	}
	r.push()
	r.fix = nil
	if r.stateFile() == "" {
		t.Error("the record is gone")
	}
	sh(t, r.src, "rm x")
	if code, errs := r.push(); code != 0 || names(t, r.dst) != ".gitignore f" {
		t.Errorf("exit %d, files %q; %s", code, names(t, r.dst), errs)
	}
}

// Two live pushes of one folder: the one that read the folder first is slower.
func TestSlowerLivePushKeepsNewFiles(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "two", "1")
	r.push()
	put(t, r.src, "two", "2")
	var n atomic.Int64
	hit, goOn := make(chan struct{}), make(chan struct{})
	r.intercept(func(w http.ResponseWriter, q *http.Request, next http.Handler) {
		if n.Add(1) == 1 {
			close(hit)
			<-goOn
		}
		next.ServeHTTP(w, q)
	})
	done := make(chan string)
	go func() { _, errs := r.push(); done <- errs }()
	<-hit
	put(t, r.src, "two", "3")
	if code, errs := r.push(); code != 0 {
		t.Fatal(errs)
	}
	close(goOn)
	errs := <-done
	if b, _ := os.ReadFile(filepath.Join(r.dst, "two")); strings.TrimSpace(string(b)) != "3" {
		t.Errorf("the old file is back: %q; the slow push said %s", b, errs)
	}
}
