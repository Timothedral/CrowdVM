//go:build linux

package mux

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

// TestPaceLab measures small calls and the link's round trip next to bulk
// transfers between a server (this process) and sandboxes, nodes and clients
// behind a slow link (a child process in the network namespace P). Run it
// through scripts/pacebench.sh.
//
//	CROWDVM_PACELAB=down1,up4,both8   transfers from, to, and in both directions at once
//	                                  (nodedown, nodeup: over node sessions; put: HTTP uploads to the server;
//	                                  alien: one from, next to N that are not the server's)
//	CROWDVM_PACELAB_PACE=off          without pacing
//	CROWDVM_PACELAB_OLD=1             sandboxes with a guest agent from before pacing
//	CROWDVM_PACELAB_SECONDS=6         per case
func TestPaceLab(t *testing.T) {
	cases := os.Getenv("CROWDVM_PACELAB")
	if cases == "" {
		t.Skip("run scripts/pacebench.sh")
	}
	if os.Getenv("CROWDVM_PACELAB_ROLE") == "peer" {
		labPeer(t)
		return
	}
	if os.Getenv("CROWDVM_PACELAB_PACE") == "off" {
		pacing.off = true
	}
	secs, _ := strconv.Atoi(os.Getenv("CROWDVM_PACELAB_SECONDS"))
	if secs == 0 {
		secs = 6
	}
	const n = 10 // sandboxes and nodes; the last one is only for small calls
	var mu sync.Mutex
	conns := map[string]*http.Transport{}
	ready := make(chan string, 2*n)
	add := func(id string, s *yamux.Session) {
		mu.Lock()
		conns[id] = Transport(s)
		mu.Unlock()
		ready <- id
		<-s.CloseChan()
	}
	var putBytes atomic.Int64
	cert := labCert(t)
	m := http.NewServeMux()
	m.HandleFunc("/guest", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		c, _, err := HijackUpgrade(w)
		if err != nil {
			return
		}
		tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
		s, err := yamux.Server(OneWrite(tc), GuestConfig())
		if err == nil {
			add("g"+id, s)
		}
	})
	m.HandleFunc("/node", func(w http.ResponseWriter, r *http.Request) {
		if s, err := Accept(w, r); err == nil {
			add("n"+r.URL.Query().Get("id"), s)
		}
	})
	m.HandleFunc("/put", func(w http.ResponseWriter, r *http.Request) { io.Copy(countTo{&putBytes}, r.Body) })
	l, err := Listen(t.Context(), "0.0.0.0:8420")
	if err != nil {
		t.Fatal(err)
	}
	go http.Serve(l, m)
	cmd := exec.Command("ip", "netns", "exec", "P", os.Args[0], "-test.run", "^TestPaceLab$")
	cmd.Env = append(os.Environ(), "CROWDVM_PACELAB_ROLE=peer", "CROWDVM_PACELAB_N="+strconv.Itoa(n))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = labDiesWithParent
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	for range 2 * n {
		select {
		case <-ready:
		case <-time.After(20 * time.Second):
			t.Fatal("the peers did not connect")
		}
	}
	get := func(ctx context.Context, id, path string, body io.Reader) (*http.Response, error) {
		mu.Lock()
		tr := conns[id]
		mu.Unlock()
		req, _ := http.NewRequestWithContext(ctx, "POST", "http://peer"+path, body)
		return tr.RoundTrip(req)
	}
	small := func(id string) float64 {
		t0 := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		resp, err := get(ctx, id, "/exec", strings.NewReader("true"))
		if err != nil {
			t.Error(err)
			return 0
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return time.Since(t0).Seconds() * 1000
	}
	peerCount := func() int64 {
		resp, err := get(t.Context(), "g9", "/count", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		v, _ := strconv.ParseInt(string(b), 10, 64)
		return v
	}
	for _, c := range strings.Split(cases, ",") {
		what := strings.TrimRight(c, "0123456789")
		k, _ := strconv.Atoi(c[len(what):])
		ctx, cancel := context.WithTimeout(t.Context(), time.Duration(secs+30)*time.Second)
		stop := make(endless)
		var in atomic.Int64
		var wg, probes sync.WaitGroup
		down := func(id string) {
			wg.Go(func() {
				resp, err := get(ctx, id, "/bytes", nil)
				if err != nil {
					return
				}
				defer resp.Body.Close()
				io.Copy(countTo{&in}, resp.Body)
			})
		}
		up := func(id string) {
			wg.Go(func() {
				if resp, err := get(ctx, id, "/put", stop); err == nil {
					resp.Body.Close()
				}
			})
		}
		in0, out0, put0 := in.Load(), peerCount(), putBytes.Load()
		t0 := time.Now()
		same := "g0"
		for i := range k {
			g, nd := fmt.Sprint("g", i), fmt.Sprint("n", i)
			switch what {
			case "down":
				down(g)
			case "up":
				up(g)
			case "both":
				down(g)
				up(fmt.Sprint("g", (i+k)%8)) // from 8 on in the same channels
			case "nodedown":
				same = "n0"
				down(nd)
			case "nodeup":
				same = "n0"
				up(nd)
			case "put":
				wg.Go(func() {
					if resp, err := get(ctx, "g9", "/upload", nil); err == nil {
						resp.Body.Close()
					}
				})
			case "alien": // traffic that is not the server's, next to one of its own
				if i == 0 {
					down(g)
				}
				wg.Go(func() {
					c, err := net.Dial("tcp", "10.9.0.14:9001")
					if err != nil {
						return
					}
					go func() { <-stop; c.Close() }()
					io.Copy(io.Discard, struct{ io.Reader }{c})
				})
			case "idle":
			default:
				t.Fatalf("case %q", c)
			}
		}
		lat := make([][]float64, 3)
		probe := func(i int, f func() float64) {
			probes.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					x := f()
					lat[i] = append(lat[i], x)
					time.Sleep(20 * time.Millisecond)
				}
			})
		}
		probe(0, func() float64 {
			t1 := time.Now()
			if c, err := net.Dial("tcp", "10.9.0.14:9000"); err == nil {
				c.Close()
			}
			return time.Since(t1).Seconds() * 1000
		})
		probe(1, func() float64 { return small("g9") })
		probe(2, func() float64 { return small(same) })
		time.Sleep(time.Duration(secs) * time.Second)
		out := peerCount()
		inN, putN, d := in.Load()-in0, putBytes.Load()-put0, time.Since(t0).Seconds()
		// Both ends stop sending. A canceled request would not do: a closed yamux
		// stream still takes what the peer sends.
		close(stop)
		probes.Wait()
		if resp, err := get(ctx, "g9", "/stop", nil); err != nil {
			t.Fatal(err)
		} else {
			resp.Body.Close()
		}
		wg.Wait()
		if ctx.Err() != nil {
			t.Errorf("%s: the transfers did not end", c)
		}
		cancel()
		s := fmt.Sprintf("LAB %-9s to server %6.1f from server %6.1f Mbit/s", c, float64(inN+putN)*8/d/1e6, float64(out-out0)*8/d/1e6)
		for i, name := range []string{"link RTT", "exec", "exec in the same sandbox"} {
			slices.Sort(lat[i])
			s += fmt.Sprintf(" | %s p50 %.0f p95 %.0f max %.0f ms", name, lat[i][len(lat[i])/2], lat[i][len(lat[i])*95/100], lat[i][len(lat[i])-1])
		}
		fmt.Println(s)
		time.Sleep(700 * time.Millisecond) // the queues empty
	}
}

// labPeer is everything beyond the link: sandboxes and nodes that connect to
// the server.
func labPeer(t *testing.T) {
	var got atomic.Int64
	var stop atomic.Pointer[endless]
	next := func() { e := make(endless); stop.Store(&e) }
	next()
	m := http.NewServeMux()
	m.HandleFunc("/stop", func(w http.ResponseWriter, r *http.Request) { e := *stop.Load(); next(); close(e) })
	m.HandleFunc("/exec", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write(bytes.Repeat([]byte("x"), 200))
	})
	m.HandleFunc("/count", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, got.Load()) })
	m.HandleFunc("/bytes", func(w http.ResponseWriter, r *http.Request) { io.Copy(w, *stop.Load()) })
	m.HandleFunc("/put", func(w http.ResponseWriter, r *http.Request) { io.Copy(countTo{&got}, r.Body) })
	m.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), "PUT", "http://10.9.0.1:8420/put", *stop.Load())
		if resp, err := (&http.Transport{}).RoundTrip(req); err == nil {
			resp.Body.Close()
		}
	})
	if l, err := net.Listen("tcp", "0.0.0.0:9000"); err == nil {
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
	}
	if l, err := net.Listen("tcp", "0.0.0.0:9001"); err == nil {
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() { io.Copy(c, struct{ io.Reader }{*stop.Load()}); c.Close() }()
			}
		}()
	}
	n, _ := strconv.Atoi(os.Getenv("CROWDVM_PACELAB_N"))
	for i := range n {
		local := &net.TCPAddr{IP: net.IPv4(10, 9, 0, byte(11+i%4))}
		go func() { // like internal/guest/channel.go
			d := net.Dialer{LocalAddr: local, Control: PromptGuest}
			if os.Getenv("CROWDVM_PACELAB_OLD") != "" {
				d.Control = nil
			}
			c, err := d.Dial("tcp", "10.9.0.1:8420")
			if err != nil {
				t.Error(err)
				return
			}
			tc, err := DialUpgrade(c, "10.9.0.1:8420", fmt.Sprint("/guest?id=", i), nil)
			if err != nil {
				t.Error(err)
				return
			}
			cfg := Config()
			cfg.ConnectionWriteTimeout, cfg.StreamOpenTimeout = GapMax, GapMax
			s, err := yamux.Client(OneWrite(tls.Client(tc, &tls.Config{InsecureSkipVerify: true})), cfg)
			if err == nil {
				Serve(s, m)
			}
		}()
		go func() {
			s, err := Dial(context.Background(), fmt.Sprint("ws://10.9.0.1:8420/node?id=", i), nil)
			if err != nil {
				t.Error(err)
				return
			}
			Serve(s, m)
		}()
	}
	time.Sleep(time.Hour) // the server kills this process
}

type countTo struct{ n *atomic.Int64 }

func (c countTo) Write(p []byte) (int, error) { c.n.Add(int64(len(p))); return len(p), nil }

// endless is a source that ends when the channel is closed.
type endless chan struct{}

func (e endless) Read(p []byte) (int, error) {
	select {
	case <-e:
		return 0, io.EOF
	default:
		return len(p), nil
	}
}

func labCert(t *testing.T) tls.Certificate {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
}

var labDiesWithParent = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
