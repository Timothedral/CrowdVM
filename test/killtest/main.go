// Killtest kills the server, the nodes and the links at random moments while
// sandboxes work, stop, resume, fork and are saved, and fails when work is lost,
// a fork is older than its source or a snapshot chain is broken. One sandbox is
// never stopped, saved or forked, so its only disk is the one on its node. The server and the crowdvm-node processes are real
// (SIGKILL, real files and databases); the machines are crowdvm-guest processes
// (driver "process"), so no KVM is needed.
//
//	go build -o /tmp/kt/ ./cmd/crowdvm-node ./cmd/crowdvm-guest
//	go run ./test/killtest -bin /tmp/kt -seed 1 -for 40s
//
// By default no periodic save falls into the run; -snap 1s adds them. Nodes are
// away for longer than -grace, and nothing may go back to an old save.
//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/crowdvm/crowdvm/internal/server"
	_ "modernc.org/sqlite"
)

var (
	bin   = flag.String("bin", "", "folder with crowdvm-node and crowdvm-guest")
	dir   = flag.String("dir", "", "work folder (default: a temporary one, removed at the end)")
	seed  = flag.Uint64("seed", 1, "random seed")
	dur   = flag.Duration("for", 40*time.Second, "how long to break things")
	snap  = flag.Duration("snap", 24*time.Hour, "periodic snapshots")
	grace = flag.Duration("grace", time.Second, "NodeLostGrace")
	count = flag.Int("sandboxes", 3, "sandboxes (forks add up to two), besides the one that is never saved")
	boots = flag.Bool("boots", false, "kill only the server, each time while a sandbox starts, and start them on the other node: they wait for their disk")
	rate  = flag.Int("rate", 4<<20, "each node's link, bytes/s")
	verb  = flag.Bool("v", false, "print every step")
	serve = flag.String("serve", "", "internal: run the server on this address")
)

func main() {
	flag.Parse()
	if *serve != "" {
		runServer()
		return
	}
	if err := run(); err != nil {
		fmt.Println("FAIL", err)
		os.Exit(1)
	}
}

// ---- the server process ----

func runServer() {
	s, err := server.New(server.Config{
		DataDir: *dir, PublicURL: "http://" + *serve, SignupCredits: 100000, NodeEarnRate: 1,
		ReaperInterval: 200 * time.Millisecond, NodeOfflineGrace: -1, RetryAfter: 1,
		SnapshotInterval: *snap, NodeLostGrace: *grace, DefaultImage: "img",
		Logger: slog.New(slog.NewTextHandler(os.Stderr, nil)),
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	key := filepath.Join(*dir, "test-key")
	if _, err := os.Stat(key); err != nil {
		u, err := s.CreateUser(server.NewUserParams{Username: "admin", Password: "password-admin", Email: "a@example.test", Admin: true})
		if err != nil {
			panic(err)
		}
		tok, err := s.NewSession(u.ID, "cli", "killtest")
		if err != nil {
			panic(err)
		}
		os.WriteFile(key, []byte(tok), 0o600)
	}
	s.Start()
	panic(http.ListenAndServe(*serve, s.Handler()))
}

// ---- processes ----

type proc struct {
	mu   sync.Mutex
	cmd  *exec.Cmd
	args []string
	log  string
	home string
}

func (p *proc) start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, _ := os.OpenFile(p.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	p.cmd = exec.Command(p.args[0], p.args[1:]...)
	p.cmd.Env = []string{"HOME=" + p.home, "PATH=" + os.Getenv("PATH"), "CROWDVM_CONFIG_DIR=" + p.home, "CROWDVM_NO_UPDATE_CHECK=1", "CROWDVM_PROCESS_BOOT_TIMEOUT=5s"}
	p.cmd.Stdout, p.cmd.Stderr = f, f
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := p.cmd.Start(); err != nil {
		panic(err)
	}
	f.Close()
}

func (p *proc) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil {
		p.cmd.Process.Kill()
		p.cmd.Wait()
		p.cmd = nil
	}
}

func (p *proc) restart() {
	if p.cmd != nil {
		p.kill()
		p.start()
	}
}

// link is a node's way to the server: throttled, and cut on demand.
type link struct {
	addr  string
	mu    sync.Mutex
	down  bool
	conns map[net.Conn]bool
	sent  atomic.Int64
}

func newLink(target string) *link {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	l := &link{addr: ln.Addr().String(), conns: map[net.Conn]bool{}}
	pipe := func(dst, src net.Conn, up bool) {
		b := make([]byte, 16<<10)
		for {
			n, err := src.Read(b)
			if n > 0 {
				if up {
					l.sent.Add(int64(n))
					time.Sleep(time.Duration(n) * time.Second / time.Duration(*rate))
				}
				if _, err := dst.Write(b[:n]); err != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		dst.Close()
		src.Close()
		l.mu.Lock()
		delete(l.conns, dst)
		delete(l.conns, src)
		l.mu.Unlock()
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", target)
			l.mu.Lock()
			if err != nil || l.down {
				c.Close()
				if s != nil {
					s.Close()
				}
			} else {
				l.conns[c], l.conns[s] = true, true
				go pipe(s, c, true)
				go pipe(c, s, false)
			}
			l.mu.Unlock()
		}
	}()
	return l
}

func (l *link) set(down bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = down
	if down {
		for c := range l.conns {
			c.Close()
		}
	}
}

// ---- the test ----

type box struct {
	id    string
	alone bool // never stopped, saved or forked
	fork  bool
	first bool // a fork nobody looked into yet: n is what its source had when it was asked for
	n     int  // the last piece of work done in it
	saved int  // work done before the last save the server confirmed
	lost  int  // work gone after a resume nobody forced
	back  int  // how often
	node  int  // -boots: where it was started last
	ready int  // process id of the machine the server reported ready: people can work in it from then on
}

type test struct {
	root, api, key string
	srv            *proc
	nodes          []*proc
	links          []*link
	mu             sync.Mutex
	boxes          []*box
	bad            []string
	sums           map[string]string
	saves          int
}

func (t *test) fail(f string, a ...any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.bad) < 20 {
		t.bad = append(t.bad, fmt.Sprintf(f, a...))
	}
}

func (t *test) say(f string, a ...any) {
	if *verb {
		fmt.Printf(time.Now().Format("05.000 ")+f+"\n", a...)
	}
}

func (t *test) do(method, path string, body any) (int, map[string]any) {
	b, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, method, t.api+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+t.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func at(m map[string]any, path string) string {
	var v any = m
	for _, k := range strings.Split(path, ".") {
		mm, _ := v.(map[string]any)
		v = mm[k]
	}
	s, _ := v.(string)
	return s
}

// machine finds the running machine of sandbox id (the newest one).
func (t *test) machine(id string) (home string, pid int) {
	var newest time.Time
	ms, _ := filepath.Glob(filepath.Join(t.root, "node*", "vm-process", "vms", id, "vm.json"))
	for _, m := range ms {
		var rec struct {
			PID       int       `json:"pid"`
			StartedAt time.Time `json:"startedAt"`
		}
		b, _ := os.ReadFile(m)
		if json.Unmarshal(b, &rec) == nil && rec.PID > 0 && rec.StartedAt.After(newest) && syscall.Kill(rec.PID, 0) == nil {
			newest, home, pid = rec.StartedAt, filepath.Join(filepath.Dir(m), "home"), rec.PID
		}
	}
	return home, pid
}

func readN(home string) int {
	b, err := os.ReadFile(filepath.Join(home, "n"))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(string(b))
	return n
}

// work does one piece of work in b, as a program in the machine would, and
// notices when earlier work is gone.
func (t *test) work(b *box, r *rand.Rand) {
	home, pid := t.machine(b.id)
	t.mu.Lock()
	ready := b.ready == pid
	t.mu.Unlock()
	if home == "" {
		return
	}
	if _, err := os.Stat(home); err != nil {
		return
	}
	if !ready { // nobody could work in it yet: did the server say it is ready?
		_, s := t.do("GET", "/sandboxes/"+b.id, nil)
		if st := at(s, "sandbox.state"); st == "ready" || st == "idle" || st == "running" {
			if h, p := t.machine(b.id); h == home && p == pid {
				t.mu.Lock()
				b.ready = pid
				t.mu.Unlock()
			}
		}
		return
	}
	n := readN(home)
	t.mu.Lock()
	if b.first {
		t.say("fork %s starts at %d, asked at %d", b.id, n, b.n)
		b.first, b.n = false, max(b.n, n)
	}
	if n < b.n && syscall.Kill(pid, 0) == nil {
		if h, p := t.machine(b.id); h == home && p == pid { // not stopping right now
			if _, err := os.Stat(home); err == nil {
				t.say("%s went back from %d to %d", b.id, b.n, n)
				b.lost += b.n - n
				b.back++
				b.n = n
			}
		}
	}
	next := b.n + 1
	t.mu.Unlock()
	if n+1 != next {
		return
	}
	if next%20 == 0 { // now and then a lot of new data
		data := make([]byte, 1<<20+r.IntN(1<<20))
		rnd := rand.NewChaCha8([32]byte{byte(next), byte(next >> 8), b.id[4]})
		rnd.Read(data)
		os.WriteFile(filepath.Join(home, "blob"), data, 0o644)
	}
	tmp := filepath.Join(home, "n.tmp")
	if os.WriteFile(tmp, []byte(strconv.Itoa(next)), 0o644) == nil && os.Rename(tmp, filepath.Join(home, "n")) == nil {
		t.mu.Lock()
		b.n = next
		t.mu.Unlock()
	}
}

func (t *test) list() []*box {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]*box(nil), t.boxes...)
}

func (t *test) user(r *rand.Rand) {
	l := t.list()
	b := l[r.IntN(len(l))]
	_, s := t.do("GET", "/sandboxes/"+b.id, nil)
	state := at(s, "sandbox.state")
	switch x := r.IntN(10); {
	case x == 0 && !b.alone && len(l) < *count+3: // in any state: refused, or with everything
		t.fork(b)
	case state == "archived" || state == "error":
		var where any
		if *boots && state == "archived" {
			t.mu.Lock()
			b.node = 1 - b.node
			where = map[string]any{"placement": map[string]any{"node": fmt.Sprint("n", b.node)}}
			t.mu.Unlock()
		}
		st, out := t.do("POST", "/sandboxes/"+b.id+"/resume", where)
		t.say("resume %s (%s): %d %s", b.id, state, st, at(out, "code"))
		t.dropFork(b, at(out, "code"))
	case state == "archiving" || b.alone:
	case x < 3 || *boots:
		st, _ := t.do("POST", "/sandboxes/"+b.id+"/stop", nil)
		t.say("stop %s: %d", b.id, st)
	case x < 7:
		t.mu.Lock()
		n := b.n
		t.saves++
		name := fmt.Sprintf("save-%d", t.saves)
		t.mu.Unlock()
		if st, _ := t.do("POST", "/saved-snapshots", map[string]any{"sandboxId": b.id, "name": name}); st/100 != 2 {
			return
		}
		go func() {
			for range 60 {
				time.Sleep(500 * time.Millisecond)
				_, s := t.do("GET", "/saved-snapshots/"+name, nil)
				switch at(s, "snapshot.status") {
				case "ready":
					t.mu.Lock()
					b.saved = max(b.saved, n)
					t.mu.Unlock()
					t.say("saved %s at %d", b.id, n)
					return
				case "failed":
					return
				}
			}
		}()
	}
}

func (t *test) fork(b *box) {
	t.mu.Lock()
	n := b.n
	t.mu.Unlock()
	st, out := t.do("POST", "/sandboxes/"+b.id+"/fork", nil)
	id := at(out, "sandbox.id")
	t.say("fork %s: %d %s %s", b.id, st, id, at(out, "code"))
	if id != "" {
		t.mu.Lock()
		t.boxes = append(t.boxes, &box{id: id, fork: true, n: n, first: true})
		t.mu.Unlock()
	}
}

// dropFork forgets a fork that was cut off before its first boot: it never had
// a disk, and its source goes on.
func (t *test) dropFork(b *box, code string) bool {
	t.mu.Lock()
	ready := b.ready
	t.mu.Unlock()
	if code != "resume_failed" || !b.fork || ready != 0 {
		return false
	}
	t.drop(b)
	return true
}

func (t *test) drop(b *box) {
	t.mu.Lock()
	t.boxes = slices.DeleteFunc(t.boxes, func(x *box) bool { return x == b })
	t.mu.Unlock()
}

// chaos breaks one thing for a while.
func (t *test) chaos(r *rand.Rand) {
	i := r.IntN(len(t.nodes))
	pause := time.Duration(r.IntN(1500)) * time.Millisecond
	if r.IntN(3) == 0 {
		pause = time.Duration(3000+r.IntN(3000)) * time.Millisecond // longer than -grace
	}
	kind := r.IntN(5)
	if *boots {
		kind, pause = 0, pause/4
		for range 1000 {
			if t.starting() {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(time.Duration(r.IntN(300)) * time.Millisecond)
	}
	switch kind {
	case 0:
		t.say("server killed for %s", pause)
		t.srv.kill()
		t.check()
		time.Sleep(pause)
		t.srv.start()
		if *boots {
			for _, n := range t.nodes { // they would wait up to 30 s before they connect again
				n.restart()
			}
		}
	case 1:
		t.say("node %d daemon killed for %s", i, pause)
		t.nodes[i].kill()
		time.Sleep(pause)
		t.nodes[i].start()
	case 2:
		t.say("node %d machine off for %s", i, pause)
		t.nodes[i].kill()
		t.signal(i, syscall.SIGKILL)
		time.Sleep(pause)
		t.nodes[i].start()
	case 4:
		// The node waits for the guests of the machines it takes over, as after
		// a boot, and gives up on them if this takes longer than its limit (5 s).
		pause = time.Duration(3000+r.IntN(6000)) * time.Millisecond
		t.say("node %d daemon restarted with slow guests and no link for %s", i, pause)
		t.links[i].set(true)
		t.nodes[i].kill()
		t.signal(i, syscall.SIGSTOP)
		t.nodes[i].start()
		time.Sleep(pause)
		t.signal(i, syscall.SIGCONT)
		t.links[i].set(false)
	case 3:
		t.say("link %d cut for %s", i, pause)
		t.links[i].set(true)
		time.Sleep(pause)
		t.links[i].set(false)
	}
}

// starting: a sandbox boots right now.
func (t *test) starting() bool {
	return slices.ContainsFunc(t.list(), func(b *box) bool {
		_, s := t.do("GET", "/sandboxes/"+b.id, nil)
		return slices.Contains([]string{"provisioning", "provisioned", "cloning"}, at(s, "sandbox.state"))
	})
}

// twice: a sandbox whose machine runs on both nodes.
func (t *test) twice() string {
	for _, b := range t.list() {
		n := 0
		ms, _ := filepath.Glob(filepath.Join(t.root, "node*", "vm-process", "vms", b.id, "vm.json"))
		for _, m := range ms {
			var rec struct {
				PID int `json:"pid"`
			}
			j, _ := os.ReadFile(m)
			if json.Unmarshal(j, &rec) == nil && rec.PID > 0 && syscall.Kill(rec.PID, 0) == nil {
				n++
			}
		}
		if n > 1 {
			return b.id
		}
	}
	return ""
}

// signal sends sig to every machine of node i.
func (t *test) signal(i int, sig syscall.Signal) {
	ms, _ := filepath.Glob(filepath.Join(t.root, fmt.Sprint("node", i), "vm-process", "vms", "*", "vm.json"))
	for _, m := range ms {
		var rec struct {
			PID int `json:"pid"`
		}
		b, _ := os.ReadFile(m)
		if json.Unmarshal(b, &rec) != nil || rec.PID <= 0 {
			continue
		}
		cmd, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", rec.PID))
		if bytes.Contains(cmd, []byte(filepath.Dir(m))) { // never a reused pid
			syscall.Kill(-rec.PID, sig)
		}
	}
}

// check reads the dead server's data: every snapshot it calls stored is there
// and whole, and every sandbox's head can be put together, from the server or
// from the nodes that still have to send it.
func (t *test) check() {
	db, err := sql.Open("sqlite", filepath.Join(t.root, "server", "crowdvm.db"))
	if err != nil {
		t.fail("%v", err)
		return
	}
	defer db.Close()
	type row struct {
		parent, sha string
		stored      bool
	}
	rows, err := db.Query(`SELECT id, COALESCE(parent_id,''), sha256, uploaded_at IS NOT NULL AND purged_at IS NULL FROM snapshots`)
	if err != nil {
		t.fail("snapshots: %v", err)
		return
	}
	snaps := map[string]row{}
	for rows.Next() {
		var id string
		var x row
		rows.Scan(&id, &x.parent, &x.sha, &x.stored)
		snaps[id] = x
	}
	rows.Close()
	for id, x := range snaps {
		if !x.stored {
			continue
		}
		p := filepath.Join(t.root, "server", "blobs", "snapshot", id)
		side, _ := os.ReadFile(p + ".sha256")
		if sum := t.sum(p); sum == "" || sum != string(side) || x.sha != "" && sum != x.sha {
			t.fail("snapshot %s is called stored but is not whole (file %.8s, checksum file %.8s, database %.8s)", id, sum, side, x.sha)
		}
	}
	heads, err := db.Query(`SELECT id, COALESCE(head_snapshot_id,'') FROM sandboxes WHERE deleted_at IS NULL`)
	if err != nil {
		t.fail("sandboxes: %v", err)
		return
	}
	defer heads.Close()
	for heads.Next() {
		var id, h string
		heads.Scan(&id, &h)
		stored := false // the layer above l
		for l := h; l != ""; {
			x, ok := snaps[l]
			if !ok {
				t.fail("sandbox %s: layer %s of its chain is gone", id, l)
				break
			}
			if stored && !x.stored {
				t.fail("sandbox %s: layer %s is not stored, but the one above it is", id, l)
			}
			if !x.stored {
				if m, _ := filepath.Glob(filepath.Join(t.root, "node*", "vm-process", "snapshots", l+".json")); len(m) == 0 {
					t.fail("sandbox %s: layer %s is neither on the server nor on a node", id, l)
				}
			}
			l, stored = x.parent, x.stored
		}
	}
}

func (t *test) sum(p string) string {
	fi, err := os.Stat(p)
	if err != nil {
		return ""
	}
	k := fmt.Sprint(p, fi.ModTime().UnixNano(), fi.Size())
	if s := t.sums[k]; s != "" {
		return s
	}
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	io.Copy(h, f)
	t.sums[k] = hex.EncodeToString(h.Sum(nil))
	return t.sums[k]
}

func (t *test) wait(what string, d time.Duration, f func() bool) error {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if f() {
			return nil
		}
	}
	return errors.New("timed out: " + what)
}

// settle resumes everything and waits until it runs.
func (t *test) settle(d time.Duration) error {
	var last string
	err := t.wait("every sandbox runs again", d, func() bool {
		ok := true
		last = ""
		for _, b := range t.list() {
			st, s := t.do("GET", "/sandboxes/"+b.id, nil)
			if st == 404 {
				continue
			}
			state := at(s, "sandbox.state")
			if state == "archived" || state == "error" {
				var where any
				if *boots && state == "archived" {
					where = map[string]any{"placement": map[string]any{}} // anywhere again
				}
				st, out := t.do("POST", "/sandboxes/"+b.id+"/resume", where)
				last += fmt.Sprintf(" %s:%s(%s) resume=%d %s", b.id, state, at(s, "sandbox.error"), st, at(out, "code"))
				if t.dropFork(b, at(out, "code")) {
					continue
				}
			}
			home, _ := t.machine(b.id)
			if state != "ready" && state != "idle" && state != "running" || home == "" {
				ok = false
				last += " " + b.id + ":" + state
			}
		}
		return ok
	})
	if err != nil {
		return fmt.Errorf("%w:%s", err, last)
	}
	return nil
}

func run() error {
	r := rand.New(rand.NewPCG(*seed, 7))
	t := &test{root: *dir, sums: map[string]string{}}
	if t.root == "" {
		d, err := os.MkdirTemp("", "kt")
		if err != nil {
			return err
		}
		t.root = d
		defer os.RemoveAll(d)
	}
	b, err := filepath.Abs(*bin)
	if err != nil {
		return err
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	os.MkdirAll(filepath.Join(t.root, "server"), 0o755)
	self, _ := os.Executable()
	t.api = "http://" + addr + "/api/v1"
	t.srv = &proc{log: filepath.Join(t.root, "server.log"), home: t.root,
		args: []string{self, "-serve", addr, "-dir", filepath.Join(t.root, "server"), "-snap", snap.String(), "-grace", grace.String()}}
	defer func() {
		t.srv.kill()
		for i, n := range t.nodes {
			n.kill()
			t.signal(i, syscall.SIGKILL)
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	stop := make(chan struct{})
	go func() { <-sig; close(stop) }()

	t.srv.start()
	if err := t.wait("server up", 20*time.Second, func() bool {
		k, _ := os.ReadFile(filepath.Join(t.root, "server", "test-key"))
		t.key = string(k)
		st, _ := t.do("GET", "/nodes", nil)
		return st == 200
	}); err != nil {
		return err
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		l := newLink(addr)
		t.links = append(t.links, l)
		nd := filepath.Join(t.root, fmt.Sprint("node", i))
		_, tok := t.do("POST", "/join-tokens", map[string]any{"name": fmt.Sprint("n", i)})
		t.nodes = append(t.nodes, &proc{log: nd + ".log", home: t.root, args: []string{filepath.Join(b, "crowdvm-node"), "run", "--data-dir", nd}})
		wg.Go(func() {
			j := exec.Command(filepath.Join(b, "crowdvm-node"), "join", "--server", "http://"+l.addr, "--token", at(tok, "token"), "--name", fmt.Sprint("n", i),
				"--driver", "process", "--guest-binary", filepath.Join(b, "crowdvm-guest"), "--ui-addr", "off", "--cpus", "16", "--memory", "32G", "--disk", "40G", "--disk-overcommit", "8",
				"--disk-reserve", "1G", "--max-sandboxes", "10", "--data-dir", nd)
			j.Env = []string{"HOME=" + t.root, "PATH=" + os.Getenv("PATH")}
			if out, err := j.CombinedOutput(); err != nil {
				errs[i] = fmt.Errorf("join: %v\n%s", err, out)
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, n := range t.nodes {
		n.start()
	}
	for i := range *count + 1 {
		var id string
		var last map[string]any
		if err := t.wait("create", 30*time.Second, func() bool {
			_, last = t.do("POST", "/sandboxes", map[string]any{"type": "small", "ttlSeconds": 86400, "placement": map[string]any{"prefer": fmt.Sprint("n", i%2)}})
			id = at(last, "sandbox.id")
			return id != ""
		}); err != nil {
			return fmt.Errorf("%w: %v", err, last)
		}
		t.boxes = append(t.boxes, &box{id: id, alone: i == *count})
	}
	if err := t.settle(2 * time.Minute); err != nil {
		return err
	}

	// Work, users and trouble at the same time.
	t0 := time.Now()
	for i := range *count + 3 {
		wr := rand.New(rand.NewPCG(*seed, uint64(100+i)))
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(50 * time.Millisecond):
				}
				if l := t.list(); i < len(l) {
					t.work(l[i], wr)
				}
			}
		}()
	}
	var kinds, ops int
	ctx, cancel := context.WithTimeout(context.Background(), *dur)
	go func() { <-stop; cancel() }()
	ur := rand.New(rand.NewPCG(*seed, 9))
	wg.Go(func() {
		for ctx.Err() == nil {
			t.user(ur)
			ops++
			time.Sleep(time.Duration(ur.IntN(400)) * time.Millisecond)
		}
	})
	for ctx.Err() == nil {
		time.Sleep(time.Duration(r.IntN(1500)) * time.Millisecond)
		t.chaos(r)
		kinds++
	}
	cancel()
	wg.Wait()
	if !*boots { // there it would hide a boot that got stuck: they are restarted with the server already
		for _, n := range t.nodes { // they wait up to 30 s before they connect again
			n.restart()
		}
	}
	if err := t.settle(90 * time.Second); err != nil {
		t.fail("%v", err)
	}
	if err := t.wait("one machine for each sandbox", 20*time.Second, func() bool { return t.twice() == "" }); err != nil {
		t.fail("%v: %s runs twice", err, t.twice())
	}
	time.Sleep(time.Second) // the workers notice what is gone
	sent := t.links[0].sent.Load() + t.links[1].sent.Load()

	// In the end one PC never comes back. Its sandboxes go on from the last
	// save when their owner says so.
	t.nodes[1].kill()
	t.signal(1, syscall.SIGKILL)
	t.srv.kill()
	t.check()
	t.srv.start()
	var gone []*box
	lost, back, work := 0, 0, 0
	for _, x := range t.list() {
		if m, _ := filepath.Glob(filepath.Join(t.root, "node1", "vm-process", "vms", x.id)); len(m) > 0 {
			gone = append(gone, x)
		}
		lost, back, work = lost+x.lost, back+x.back, work+x.n
	}
	if back > 0 {
		t.fail("work was lost")
	}
	if err := t.wait("the server is up again", 20*time.Second, func() bool { st, _ := t.do("GET", "/nodes", nil); return st == 200 }); err != nil {
		return err
	}
	time.Sleep(2 * time.Second) // node 0 is back
	for _, x := range gone {
		t.do("POST", "/sandboxes/"+x.id+"/stop", map[string]any{"force": true})
	}
	for _, x := range gone { // one that was never saved has nothing to go on from
		_, s := t.do("GET", "/sandboxes/"+x.id, nil)
		if sb, _ := s["sandbox"].(map[string]any); x.saved == 0 && sb["snapshotAvailable"] == false {
			t.drop(x)
		}
	}
	if err := t.settle(60 * time.Second); err != nil {
		t.fail("after the loss of a node: %v", err)
	}
	time.Sleep(time.Second)
	for _, x := range gone {
		home, _ := t.machine(x.id)
		if n := readN(home); n < x.saved {
			t.fail("sandbox %s was saved at %d, but went on from %d", x.id, x.saved, n)
		}
	}
	if *boots {
		log, _ := os.ReadFile(t.srv.log)
		t.say("%d boots went on after a restart of the server", bytes.Count(log, []byte("continuing a boot")))
	}
	res := "OK  "
	if len(t.bad) > 0 {
		res = "BAD "
	}
	fmt.Printf("%s seed %d: %.0f s, %d breaks, %d user actions, %d saves, %.0f MB sent; %d pieces of work, went back %d times and lost %d; %d sandboxes on the lost node went on from their save; %d problems\n",
		res, *seed, time.Since(t0).Seconds(), kinds, ops, t.saves, float64(sent)/1e6, work, back, lost, len(gone), len(t.bad))
	if len(t.bad) > 0 {
		return errors.New(strings.Join(t.bad, "\n     "))
	}
	return nil
}
