// Command cli-link stands between a CLI and a real guest agent on a bad link:
// a minimal CrowdVM server that cuts streams, drops answers, refuses
// connections or goes silent. run.sh drives it.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	listen = flag.String("listen", "10.99.0.1:8420", "")
	guest  = flag.String("guest", "http://127.0.0.1:7070", "")
	fault  = flag.String("fault", "", "cut | cutonce | refuse | 502 | silent | drop-start | drop-create")
	after  = flag.Duration("after", 3*time.Second, "start of the fault, from the first command (0: from the start)")
	length = flag.Duration("for", 25*time.Second, "how long it lasts")
	dev    = flag.String("dev", "", "network device that goes silent")
)

// link is the listener; it can lose its connections and stop accepting.
type link struct {
	mu    sync.Mutex
	l     net.Listener
	conns map[*conn]bool
}

type conn struct {
	net.Conn
	k    *link
	read atomic.Int64
}

func (c *conn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if *fault == "cutonce" && !dropped.Load() && c.read.Add(int64(n)) > 9<<20 {
		dropped.Store(true)
		c.reset() // after 9 MiB
	}
	return n, err
}

func (c *conn) Close() error {
	c.k.mu.Lock()
	delete(c.k.conns, c)
	c.k.mu.Unlock()
	return c.Conn.Close()
}

func (c *conn) reset() { c.Conn.(*net.TCPConn).SetLinger(0); c.Conn.Close() }

func (k *link) open() {
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	k.mu.Lock()
	k.l = l
	k.mu.Unlock()
	go srv.Serve(l)
}

func (k *link) cut() {
	k.mu.Lock()
	defer k.mu.Unlock()
	for c := range k.conns {
		c.reset()
	}
}

// listener wraps accepted connections.
type listener struct{ net.Listener }

func (l listener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	w := &conn{Conn: c, k: k}
	k.mu.Lock()
	k.conns[w] = true
	k.mu.Unlock()
	return w, nil
}

var (
	k       = &link{conns: map[*conn]bool{}}
	srv     = &server{}
	bad     atomic.Bool // answer 502
	begin   sync.Once
	dropped atomic.Bool
)

type server struct {
	http.Server
	mu      sync.Mutex
	created map[string]time.Time
	byKey   map[string]string
	deleted map[string]time.Time
}

func (s *server) Serve(l net.Listener) { _ = s.Server.Serve(listener{l}) }

// happen runs the fault.
func happen() {
	time.Sleep(*after)
	end := time.Now().Add(*length)
	log.Printf("fault %s", *fault)
	switch *fault {
	case "cut":
		for time.Now().Before(end) {
			k.cut()
			time.Sleep(time.Second)
		}
	case "refuse":
		k.mu.Lock()
		k.l.Close()
		k.mu.Unlock()
		k.cut()
		time.Sleep(*length)
		k.open()
	case "502":
		bad.Store(true)
		k.cut()
		time.Sleep(*length)
		bad.Store(false)
	case "silent":
		tc := func(loss string) {
			if out, err := exec.Command("tc", "qdisc", "change", "dev", *dev, "root", "netem", "loss", loss).CombinedOutput(); err != nil {
				log.Fatalf("tc: %v %s", err, out)
			}
		}
		tc("100%")
		time.Sleep(*length)
		tc("0%")
	}
	log.Printf("fault over")
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

type obj = map[string]any

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	log.Printf("%s %s", r.Method, r.URL.Path)
	if bad.Load() {
		reply(w, 502, obj{"error": "sandbox_direct_failed", "code": "sandbox_direct_failed", "message": "the machine did not complete the call"})
		return
	}
	rest, isAPI := strings.CutPrefix(r.URL.Path, "/api/v1/")
	if !isAPI { // signed URLs: /signed?path=
		s.guest(w, r, "files/raw")
		return
	}
	switch parts := strings.SplitN(rest, "/", 3); {
	case rest == "sandboxes" && r.Method == "POST":
		s.mu.Lock()
		id := s.byKey[r.Header.Get("Idempotency-Key")]
		if id == "" {
			id = fmt.Sprintf("bx_link%04d", len(s.created)+1)
			s.byKey[r.Header.Get("Idempotency-Key")] = id
			s.created[id] = time.Now()
			log.Printf("CREATED %s", id)
		}
		s.mu.Unlock()
		if *fault == "drop-create" && dropped.CompareAndSwap(false, true) {
			k.cut()
			return
		}
		reply(w, 201, obj{"id": id, "sandbox": s.sandbox(id)})
	case parts[0] == "deletion-operations":
		reply(w, 200, obj{"operation": s.operation(strings.TrimPrefix(parts[1], "op_"))})
	case parts[0] != "sandboxes" || len(parts) < 2:
		reply(w, 200, obj{})
	case len(parts) == 2 && r.Method == "DELETE":
		s.mu.Lock()
		s.deleted[parts[1]] = time.Now()
		s.mu.Unlock()
		reply(w, 202, obj{"operation": s.operation(parts[1])})
	case len(parts) == 2:
		reply(w, 200, obj{"sandbox": s.sandbox(parts[1])})
	case parts[2] == "files/upload-url" || parts[2] == "files/download-url":
		var q struct{ Path string }
		json.NewDecoder(r.Body).Decode(&q)
		reply(w, 200, obj{"url": "/signed?path=" + url.QueryEscape(q.Path), "path": q.Path, "method": "PUT"})
	default:
		if parts[2] == "commands" && r.Method == "POST" {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			var q struct{ Command string }
			json.Unmarshal(body, &q)
			if q.Command != "true" {
				if *after > 0 {
					begin.Do(func() { go happen() })
				}
				if *fault == "drop-start" && dropped.CompareAndSwap(false, true) {
					// The sandbox gets it; the answer never arrives.
					req, _ := http.NewRequest("POST", *guest+"/v1/commands", strings.NewReader(string(body)))
					req.Header.Set("Authorization", "Bearer tok")
					if resp, err := http.DefaultClient.Do(req); err == nil {
						resp.Body.Close()
					}
					k.cut()
					return
				}
			}
		}
		s.guest(w, r, parts[2])
	}
}

func (s *server) sandbox(id string) obj {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := "ready"
	if t, ok := s.created[id]; ok && time.Since(t) < time.Second {
		state = "provisioning"
	}
	return obj{"id": id, "state": state}
}

func (s *server) operation(id string) obj {
	s.mu.Lock()
	defer s.mu.Unlock()
	status := "processing"
	if time.Since(s.deleted[id]) > 5*time.Second {
		status = "completed"
	}
	return obj{"id": "op_" + id, "kind": "sandbox", "targetId": id, "status": status}
}

func (s *server) guest(w http.ResponseWriter, r *http.Request, rest string) {
	u, _ := url.Parse(*guest)
	rp := &httputil.ReverseProxy{FlushInterval: -1, ErrorLog: log.New(io.Discard, "", 0), Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(u)
		pr.Out.URL.Path = "/v1/" + rest
		pr.Out.Header.Set("Authorization", "Bearer tok")
	}}
	rp.ServeHTTP(w, r)
}

func main() {
	flag.Parse()
	log.SetOutput(os.Stdout)
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	srv.created, srv.byKey, srv.deleted = map[string]time.Time{}, map[string]string{}, map[string]time.Time{}
	srv.Handler = srv
	k.open()
	if *after == 0 {
		go happen()
	}
	select {}
}
