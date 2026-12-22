package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/guest"
	"github.com/crowdvm/crowdvm/internal/proto"
)

// syncServer serves the sandbox API from real guest agents, one home each.
type syncServer struct {
	*httptest.Server
	t     *testing.T
	mu    sync.Mutex
	homes map[string]string
	h     map[string]http.Handler
	calls []string
	fix   func(command string) string // changes a command before it runs, may be nil
}

func newSyncServer(t *testing.T) *syncServer {
	s := &syncServer{t: t, homes: map[string]string{}, h: map[string]http.Handler{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *syncServer) add() string {
	home, _ := filepath.EvalSymlinks(s.t.TempDir())
	id := fmt.Sprintf("bx_test%04d", len(s.homes)+1)
	g, err := guest.New(guest.Options{Home: home, Unprivileged: true, Logger: log.New(io.Discard, "", 0),
		Config: proto.GuestConfig{SandboxID: id, Token: "t"}})
	if err != nil {
		s.t.Fatal(err)
	}
	s.homes[id], s.h[id] = home, g.Handler()
	return id
}

func (s *syncServer) serve(w http.ResponseWriter, r *http.Request) {
	id, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/v1/sandboxes/"), "/")
	s.mu.Lock()
	s.calls = append(s.calls, r.Method+" "+rest)
	h, home, fix := s.h[id], s.homes[id], s.fix
	s.mu.Unlock()
	if h == nil || rest == "" {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": h != nil, "sandbox": map[string]any{"id": id, "state": "ready", "status": "ready"}})
		return
	}
	if r.Method == "POST" && rest == "commands" {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		// The paths of a real sandbox, which this one keeps below its home.
		cmd := strings.ReplaceAll(fmt.Sprint(m["command"]), "/home/user", home)
		cmd = strings.ReplaceAll(cmd, "/tmp/crowdvm-", home+"/.local/state/crowdvm-guest/tmp/crowdvm-")
		if fix != nil {
			cmd = fix(cmd)
		}
		m["command"] = cmd
		b, _ := json.Marshal(m)
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path = "/v1/" + rest
	r2.Header.Set("Authorization", "Bearer t")
	h.ServeHTTP(w, r2)
}

// cli is one computer: it runs the CLI with its own memory of what it pushed.
func (s *syncServer) cli(config string, args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	env := map[string]string{"CROWDVM_API_BASE": s.URL + "/api/v1", "CROWDVM_API_KEY": "cvm_test", "CROWDVM_NO_UPDATE": "1", "HOME": config}
	a := &App{Out: &out, Err: &errb, ConfigDir: config, Getenv: func(k string) string { return env[k] }, Poll: 20 * time.Millisecond}
	code = a.Execute(context.Background(), args)
	return code, out.String(), errb.String()
}

func (s *syncServer) must(config string, args ...string) string {
	s.t.Helper()
	code, out, errs := s.cli(config, args...)
	if code != 0 {
		s.t.Fatalf("crowdvm %v: exit %d\n%s\n%s", args, code, out, errs)
	}
	return out
}

func sh(t *testing.T, dir, script string) string {
	t.Helper()
	c := exec.Command("bash", "-ec", script)
	c.Dir = dir
	b, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, b)
	}
	return string(b)
}

// walk returns path -> "mode content" of every file and link below dir.
func walk(t *testing.T, dir string, skip ...string) map[string]string {
	m := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if slices.Contains(skip, rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		st, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			l, err := os.Readlink(p)
			m[rel] = "-> " + l
			return err
		}
		b, err := os.ReadFile(p)
		m[rel] = fmt.Sprintf("%o %s", st.Mode().Perm(), b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func diffTrees(want, got map[string]string) (d []string) {
	for p, w := range want {
		if g, ok := got[p]; !ok {
			d = append(d, fmt.Sprintf("missing %q", p))
		} else if g != w {
			d = append(d, fmt.Sprintf("differs %q: want %.60q got %.60q", p, w, g))
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			d = append(d, fmt.Sprintf("stale %q", p))
		}
	}
	slices.Sort(d)
	return d
}

// mutate makes one random change below dir. Some names need care: spaces, a
// newline, bytes that are not UTF-8.
func mutate(r *rand.Rand, dir string) string {
	names := []string{"a", "b.go", "c d", "d", "e/f", "e/g", "d/x", "d/y/z", "ü.txt", "n\nl", "\xff\xfe", "b.go/in", ".hid", "-dash", "'q'", "$v"}
	pick := func() string { return filepath.Join(dir, names[r.IntN(len(names))]) }
	p, q := pick(), pick()
	text := func() []byte {
		b := make([]byte, []int{0, 1, 10, 10, 10, 5000, 300000}[r.IntN(7)])
		for i := range b {
			b[i] = byte(r.IntN(256))
		}
		return b
	}
	fresh := func(p string) { // p's folders exist and p does not
		for d := filepath.Dir(p); len(d) > len(dir); d = filepath.Dir(d) {
			if st, err := os.Lstat(d); err == nil && !st.IsDir() {
				os.Remove(d)
			}
		}
		os.RemoveAll(p)
		os.MkdirAll(filepath.Dir(p), 0o755)
	}
	op := r.IntN(9)
	switch op {
	case 0, 1:
		fresh(p)
		os.WriteFile(p, text(), []os.FileMode{0o644, 0o755, 0o600}[r.IntN(3)])
	case 2: // same size, same mtime, same inode
		if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			b, _ := os.ReadFile(p)
			b[r.IntN(len(b))]++
			if f, err := os.OpenFile(p, os.O_WRONLY, 0); err == nil {
				f.Write(b)
				f.Close()
				os.Chtimes(p, st.ModTime(), st.ModTime())
			}
		}
	case 3:
		os.RemoveAll(p)
	case 4:
		if _, err := os.Lstat(p); err == nil && !strings.HasPrefix(q, p) && !strings.HasPrefix(p, q) {
			fresh(q)
			os.Rename(p, q)
		}
	case 5:
		if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() {
			os.Chmod(p, st.Mode().Perm()^0o111)
		}
	case 6:
		fresh(p)
		os.Symlink([]string{"a", "/etc", "e", "nowhere", "\xff"}[r.IntN(5)], p)
	case 7: // a folder becomes a link to a copy of itself
		if st, err := os.Lstat(p); err == nil && st.IsDir() {
			os.RemoveAll(p + ".copy")
			os.Rename(p, p+".copy")
			os.Symlink(filepath.Base(p)+".copy", p)
		}
	case 8:
		os.Chtimes(p, time.Now(), time.Now())
	}
	return fmt.Sprintf("%d %q %q", op, names, p)
}

func gitProject(t *testing.T) string {
	src := filepath.Join(t.TempDir(), "proj")
	os.MkdirAll(src, 0o755)
	sh(t, src, "git init -q . && echo one > f && echo out/ > .gitignore && git add . && git -c user.name=t -c user.email=t@t commit -qm x")
	return src
}

// TestSyncRandom edits both sides at random, pushes from two computers and
// from a second project of the same name, and compares each push with what
// unpacking everything (0.1.3) does to a copy of the sandbox. The only
// difference allowed, and then required: a file that the same folder pushed
// last, unchanged there and gone here, is deleted.
// CROWDVM_SYNC_ROUNDS and CROWDVM_SYNC_SEED widen it.
func TestSyncRandom(t *testing.T) {
	rounds, seed := 25, uint64(1)
	fmt.Sscan(os.Getenv("CROWDVM_SYNC_ROUNDS"), &rounds)
	fmt.Sscan(os.Getenv("CROWDVM_SYNC_SEED"), &seed)
	for n := range 6 {
		git := n%2 == 0
		t.Run(fmt.Sprintf("%d-git=%v", n, git), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, uint64(n)))
			s := newSyncServer(t)
			id := s.add()
			dst := filepath.Join(s.homes[id], "proj")
			var srcs []string
			for range 2 {
				src := filepath.Join(t.TempDir(), "proj")
				os.MkdirAll(src, 0o755)
				if git {
					sh(t, src, "git init -q . && printf 'out/\\n*.log\\n' > .gitignore")
				}
				srcs = append(srcs, src)
			}
			pcs := []string{t.TempDir(), t.TempDir()}
			app := &App{}
			app.defaults()
			var lastBy string // pushed last, and what
			var last map[string]string
			memory := map[string]bool{} // these pushers remember their last push
			full, deleted, failed := 0, 0, 0
			for i := range rounds {
				who := []int{0, 0, 0, 0, 0, 1, 2, 3}[r.IntN(8)]
				pc, src := pcs[who%2], srcs[who/2]
				by := pc + src
				for range r.IntN(6) {
					mutate(r, src)
				}
				if git && r.IntN(4) == 0 {
					sh(t, src, "git add -A . 2>/dev/null || true")
				}
				if git && r.IntN(6) == 0 { // a file changes sides
					os.RemoveAll(filepath.Join(src, ".gitignore"))
					os.WriteFile(filepath.Join(src, ".gitignore"), []byte([]string{"out/\n*.log\n", "out/\n*.log\n/a\ne/\n"}[r.IntN(2)]), 0o644)
				}
				if r.IntN(10) == 0 {
					os.RemoveAll(filepath.Join(pc, "push"))
					memory[pc+srcs[0]], memory[pc+srcs[1]] = false, false
				}
				os.MkdirAll(dst, 0o755)
				if r.IntN(2) == 0 {
					for range r.IntN(4) {
						mutate(r, dst)
					}
				}
				if r.IntN(15) == 0 { // the sandbox loses its record
					m, _ := filepath.Glob(filepath.Join(s.homes[id], ".crowdvm/push/*"))
					for _, f := range m {
						os.Truncate(f, 20)
					}
					last = nil
				}

				before, here := walk(t, dst), walk(t, src)
				files, _ := app.pushFiles(src)
				local := map[string]string{}
				for _, f := range files {
					if v, ok := here[f.rel]; ok {
						var mode int
						if n, _ := fmt.Sscanf(v, "%o ", &mode); n == 1 && f.gitMode == 0o100755 {
							v = fmt.Sprintf("%o%s", mode|0o111, v[3:]) // git's index says so
						}
						local[f.rel] = v
					}
				}
				oracle := filepath.Join(t.TempDir(), "o")
				sh(t, dst, "cp -a . '"+oracle+"'; cp -a . '"+oracle+"2'")
				mayGo := map[string]bool{}
				for p, v := range last {
					if _, ok := here[p]; !ok && lastBy == by && memory[by] && before[p] == v {
						mayGo[p] = true
						os.Remove(filepath.Join(oracle, p))
						for d := filepath.Dir(p); d != "." && os.Remove(filepath.Join(oracle, d)) == nil; d = filepath.Dir(d) {
						}
					}
				}
				var tarred bytes.Buffer
				if _, _, err := writeTarGz(&tarred, src, files, "", nil); err != nil {
					t.Fatal(err)
				}
				untar := func(dir string) (map[string]string, error) {
					c := exec.Command("tar", "-xz", "-C", dir)
					c.Stdin = bytes.NewReader(tarred.Bytes())
					err := c.Run()
					return walk(t, dir), err
				}
				want, tarErr := untar(oracle)

				code, out, errs := s.cli(pc, "exec", id, "--push", src, "--", "echo ran")
				got := walk(t, dst)
				if strings.Contains(errs, "sending everything") { // which deletes nothing
					clear(mayGo)
					want, tarErr = untar(oracle + "2")
				}
				where := fmt.Sprintf("seed %d round %d pusher %d: exit %d, tar %v\n%s", seed, i, who, code, tarErr, errs)
				if strings.Contains(errs, "sending everything") {
					full++
				}
				for p, v := range before {
					if g, ok := got[p]; !(ok && (g == v || g == local[p] || g == want[p]) || mayGo[p] && !ok) {
						t.Fatalf("lost %q (%.40q)\n%s", p, v, where)
					}
				}
				switch {
				case code == 0 && tarErr == nil:
					if d := diffTrees(want, got); len(d) > 0 {
						t.Fatalf("%s\n%s", strings.Join(d, "\n"), where)
					}
				case code == 0: // only a link here for a folder with files there may be left out
					for p, v := range local {
						if st, err := os.Lstat(filepath.Join(dst, p)); got[p] != v && !(strings.HasPrefix(v, "-> ") && err == nil && st.IsDir()) {
							t.Fatalf("%q is not there\n%s", p, where)
						}
					}
				case code != 125 || out != "":
					t.Fatalf("a failed push must end 125 and run nothing: %q\n%s", out, where)
				case tarErr == nil:
					t.Fatalf("tar can do it\n%s", where)
				default:
					failed++
					for p := range before {
						if _, ok := got[p]; !ok {
							t.Fatalf("a failed push deleted %q\n%s", p, where)
						}
					}
					// Go on with an empty folder, or most rounds would fail from here on.
					os.RemoveAll(dst)
					last = nil
					continue
				}
				if strings.Contains(errs, "sending everything") {
					// Nothing had changed when it found a link in the way: the same
					// folder's record is still true. Otherwise the sandbox forgets.
					if !strings.Contains(errs, "is a link or a mount") || lastBy != by {
						last = nil
					}
					continue
				}
				deleted += len(mayGo)
				lastBy, last = by, maps.Clone(local)
				for p, v := range local {
					if got[p] != v {
						delete(last, p)
					}
				}
				memory[by] = true
			}
			t.Logf("%d rounds: %d full pushes, %d failed as tar does, %d files deleted", rounds, full, failed, deleted)
		})
	}
}

// put writes files given as path, content, path, content, ...
func put(t *testing.T, dir string, files ...string) {
	t.Helper()
	for i := 0; i < len(files); i += 2 {
		p := filepath.Join(dir, files[i])
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(files[i+1]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func names(t *testing.T, dir string) string {
	return strings.Join(slices.Sorted(maps.Keys(walk(t, dir))), " ")
}

// A push deletes a file only if this folder pushed it and nobody changed it.
func TestPushKeepsOthersFiles(t *testing.T) {
	t.Parallel()
	s := newSyncServer(t)
	id, src, other, pc := s.add(), gitProject(t), gitProject(t), t.TempDir()
	dst := filepath.Join(s.homes[id], "proj")
	push := func(dir, wantFiles, wantSaid string) {
		t.Helper()
		code, _, errs := s.cli(pc, "exec", id, "--push", dir, "--", "true")
		if got := names(t, dst); code != 0 || got != wantFiles || !strings.Contains(errs, wantSaid) {
			t.Fatalf("exit %d, files %q, want %q; said %s", code, got, wantFiles, errs)
		}
	}
	put(t, src, "gone", "1", "edited", "1", "dist/x", "1")
	push(src, ".gitignore dist/x edited f gone", "pushed 5 ")
	// Deleted here: one goes, the one edited there stays.
	put(t, dst, "edited", "mine")
	os.Remove(filepath.Join(src, "gone"))
	os.Remove(filepath.Join(src, "edited"))
	push(src, ".gitignore dist/x edited f", "kept in the sandbox: edited\n")
	push(src, ".gitignore dist/x edited f", "pushed 0 files (0 B) to /home/user/proj, 3 unchanged")
	// Ignored from now on, and built in both places.
	put(t, src, ".gitignore", "dist/\n", "late", "1")
	push(src, ".gitignore dist/x edited f late", "kept in the sandbox: dist/x\n")
	// Another project of the same name deletes nothing of the first one ...
	put(t, other, "f", "other", "new", "1")
	push(other, ".gitignore dist/x edited f late new", "kept in the sandbox: late\n")
	// ... and after it the first one deletes nothing either.
	put(t, src, "f", "other")
	push(src, ".gitignore dist/x edited f late new", "")
	push(other, ".gitignore dist/x edited f late new", "")
	os.Remove(filepath.Join(src, "late"))
	os.Remove(filepath.Join(src, "f"))
	push(src, ".gitignore dist/x edited f late new", "kept in the sandbox: f")
}

// Behind a link in the sandbox is somebody else's file, or another one of this push.
func TestPushThroughLinks(t *testing.T) {
	t.Parallel()
	s := newSyncServer(t)
	id, src, pc := s.add(), gitProject(t), t.TempDir()
	dst := filepath.Join(s.homes[id], "proj")
	put(t, src, "e/x", "ex", "data/x", "1")
	s.must(pc, "push", id, src)
	sh(t, dst, "ln -s e d; mv data ../moved; ln -s ../moved data")
	put(t, src, "d/x", "dx")
	os.Remove(filepath.Join(src, "data/x"))
	if out := s.must(pc, "exec", id, "--push", src, "--", "cat e/x data/x"); out != "ex1" {
		t.Fatalf("%q", out) // unpacking everything writes d/x to e/x too, and then e/x
	}
}

// A folder with files is never replaced: not by a link, and for a file the
// push fails, as unpacking everything does.
func TestPushKeepsFolders(t *testing.T) {
	t.Parallel()
	s := newSyncServer(t)
	id, src, pc := s.add(), gitProject(t), t.TempDir()
	dst := filepath.Join(s.homes[id], "proj")
	s.must(pc, "push", id, src)
	put(t, dst, "node_modules/a", "installed", "build/b", "built")
	os.Symlink("/elsewhere", filepath.Join(src, "node_modules"))
	put(t, src, "f", "two")
	for range 2 {
		code, out, errs := s.cli(pc, "exec", id, "--push", src, "--", "cat f node_modules/a")
		if code != 0 || out != "twoinstalled" || !strings.Contains(errs, "kept: node_modules\n") {
			t.Fatalf("exit %d %q %s", code, out, errs)
		}
	}
	put(t, src, "build", "a file")
	code, out, errs := s.cli(pc, "exec", id, "--push", src, "--", "echo ran")
	if code != 125 || out != "" || !strings.Contains(errs, "build is a file here and a folder with files in the sandbox") {
		t.Fatalf("exit %d %q %s", code, out, errs)
	}
	if got := names(t, dst); got != ".gitignore build/b f node_modules/a" {
		t.Fatal(got)
	}
}

// What a killed push leaves does not hold up the next one.
func TestPushAfterKill(t *testing.T) {
	t.Parallel()
	s := newSyncServer(t)
	id, src, pc := s.add(), gitProject(t), t.TempDir()
	s.must(pc, "push", id, src)
	uploading := make(chan struct{})
	var once sync.Once
	next := s.h[id]
	s.h[id] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			first := false
			once.Do(func() { first = true })
			if first {
				io.Copy(io.Discard, r.Body)
				close(uploading)
				<-r.Context().Done()
				return
			}
		}
		next.ServeHTTP(w, r)
	})
	put(t, src, "f", "two")
	exe, _ := os.Executable()
	c := exec.Command(exe, "-test.run", "^TestPushChild$")
	c.Env = append(os.Environ(), "PUSH_CHILD=1", "CROWDVM_API_BASE="+s.URL+"/api/v1", "CROWDVM_API_KEY=cvm_test", "CROWDVM_NO_UPDATE=1", "PUSH_ARGS="+pc+"\n"+id+"\n"+src)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	<-uploading
	time.Sleep(time.Second)
	c.Process.Kill()
	c.Wait()
	start := time.Now()
	if out := s.must(pc, "exec", id, "--push", src, "--timeout", "5", "--", "cat f"); out != "two" || time.Since(start) > 10*time.Second {
		t.Fatalf("%q after %s", out, time.Since(start))
	}
}

// TestPushChild is the push that TestPushAfterKill kills.
func TestPushChild(t *testing.T) {
	if os.Getenv("PUSH_CHILD") == "" {
		t.Skip("run by TestPushAfterKill")
	}
	args := strings.Split(os.Getenv("PUSH_ARGS"), "\n")
	a := &App{Out: io.Discard, Err: io.Discard, ConfigDir: args[0], Getenv: os.Getenv}
	a.Execute(context.Background(), []string{"push", args[1], args[2]})
}

// A push waits for another one to the same folder and says so. If that takes
// too long, exec ends 125 without having run the command.
func TestPushBusy(t *testing.T) {
	defer func(d time.Duration) { busyLimit = d }(busyLimit)
	s := newSyncServer(t)
	id, src, pc := s.add(), gitProject(t), t.TempDir()
	s.must(pc, "push", id, src)
	locks, _ := filepath.Glob(filepath.Join(s.homes[id], ".crowdvm/push/*.lock"))
	if len(locks) != 1 {
		t.Fatal(locks)
	}
	hold := func() func() {
		f, _ := os.Open(locks[0])
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		return func() { f.Close() }
	}
	put(t, src, "f", "two")
	time.AfterFunc(8*time.Second, hold())
	code, out, errs := s.cli(pc, "exec", id, "--push", src, "--timeout", "3", "--", "cat f")
	if code != 0 || out != "two" || !strings.Contains(errs, "waiting for another push to /home/user/proj") {
		t.Fatalf("exit %d %q %s", code, out, errs)
	}
	busyLimit = time.Second
	put(t, src, "f", "three")
	defer hold()()
	code, out, errs = s.cli(pc, "exec", id, "--push", src, "--timeout", "3", "--", "cat f")
	if code != 125 || out != "" || !strings.Contains(errs, "another push to /home/user/proj is still running") {
		t.Fatalf("exit %d %q %s", code, out, errs)
	}
	noUploads(t, s, id)
}

func noUploads(t *testing.T, s *syncServer, id string) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(s.homes[id], ".local/state/crowdvm-guest/tmp/crowdvm-*")); len(left) > 0 {
		t.Fatalf("left in the sandbox: %v", left)
	}
}

// Without python3, or when the check breaks, everything is sent as in 0.1.3.
func TestPushWithoutCheck(t *testing.T) {
	t.Parallel()
	for name, fix := range map[string]func(string) string{
		"no python3": func(c string) string { return strings.ReplaceAll(c, "/usr/bin/python3", "/nowhere/python3") },
		"breaks":     func(c string) string { return strings.ReplaceAll(c, `("`, `("x`) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSyncServer(t)
			id, src, pc := s.add(), gitProject(t), t.TempDir()
			for i, fix := range []func(string) string{nil, fix, nil} {
				put(t, src, "f", fmt.Sprint(i))
				s.fix = fix
				code, out, errs := s.cli(pc, "exec", id, "--push", src, "--", "cat f")
				if code != 0 || out != fmt.Sprint(i) || strings.Contains(errs, "sending everything") != (fix != nil) {
					t.Fatalf("exit %d %q %s", code, out, errs)
				}
				noUploads(t, s, id)
			}
		})
	}
}

// A push that fails half way, such as on a full disk, leaves nothing behind.
func TestPushFullDisk(t *testing.T) {
	t.Parallel()
	s := newSyncServer(t)
	id, src, pc := s.add(), gitProject(t), t.TempDir()
	put(t, src, "big", strings.Repeat("x", 3<<20))
	// Files larger than 1 MiB fail with EFBIG, which the check takes for a full disk here.
	s.fix = func(c string) string {
		if !strings.Contains(c, "python3") {
			return c
		}
		c = strings.Replace(c, "exec(zlib", "import errno,resource,signal;errno.ENOSPC=errno.EFBIG;signal.signal(signal.SIGXFSZ,signal.SIG_IGN);exec(zlib", 1)
		return "ulimit -f 1024; " + c
	}
	code, out, errs := s.cli(pc, "exec", id, "--push", src, "--", "echo ran")
	if code != 125 || out != "" || !strings.Contains(errs, "File too large") {
		t.Fatalf("exit %d %q %s", code, out, errs)
	}
	if got := names(t, filepath.Join(s.homes[id], "proj")); strings.Contains(got, "tmp") || strings.Contains(got, "big") {
		t.Fatal(got)
	}
	noUploads(t, s, id)
	s.fix = nil
	if out := s.must(pc, "exec", id, "--push", src, "--", "wc -c < big"); out != "3145728\n" {
		t.Fatal(out)
	}
}

// Two names of one folder share its record; a log that grows can be pushed.
func TestPushOddities(t *testing.T) {
	t.Parallel()
	s := newSyncServer(t)
	id, src, pc := s.add(), gitProject(t), t.TempDir()
	dst := filepath.Join(s.homes[id], "proj")
	s.must(pc, "push", id, src, "--to", "sl")
	os.Rename(filepath.Join(s.homes[id], "sl"), dst)
	os.Symlink("proj", filepath.Join(s.homes[id], "sl"))
	put(t, src, "g", "1")
	s.must(pc, "push", id, src, "--to", "sl/")
	os.Remove(filepath.Join(src, "g"))
	s.must(pc, "push", id, src, "--to", "/home/user/./sl")
	if got := names(t, dst); got != ".gitignore f" {
		t.Fatal(got)
	}
	other := gitProject(t) // pushes the same f under the other name
	s.must(pc, "push", id, other)
	os.Remove(filepath.Join(src, "f"))
	s.must(pc, "push", id, src, "--to", "sl")
	if got := names(t, dst); got != ".gitignore f" {
		t.Fatal(got)
	}
	put(t, src, "f", "two")
	os.Chmod(filepath.Join(src, "f"), 0o666)
	s.must(pc, "push", id, src)
	if st, _ := os.Stat(filepath.Join(dst, "f")); st.Mode() != 0o644 {
		t.Fatal(st.Mode())
	}
	stop, done := make(chan bool), make(chan bool)
	go func() {
		defer close(done)
		f, _ := os.Create(filepath.Join(src, "app.log"))
		defer f.Close()
		for {
			select {
			case <-stop:
				return
			default:
				f.WriteString("a line\n")
			}
		}
	}()
	for range 5 {
		if code, _, errs := s.cli(pc, "push", id, src); code != 0 || strings.Contains(errs, "sending everything") {
			t.Errorf("exit %d %s", code, errs)
		}
	}
	close(stop)
	<-done
}

// Two pushes of different trees at once: every file is whole, and those of
// the last push are all there.
func TestPushTwoAtOnce(t *testing.T) {
	t.Parallel()
	s := newSyncServer(t)
	id := s.add()
	dst := filepath.Join(s.homes[id], "proj")
	var srcs, pcs []string
	for i := range 2 {
		d := filepath.Join(t.TempDir(), "proj")
		for j := range 40 {
			put(t, d, fmt.Sprint("f", j), fmt.Sprint("tree ", i))
		}
		srcs, pcs = append(srcs, d), append(pcs, t.TempDir())
	}
	for range 4 {
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Go(func() {
				if code, _, e := s.cli(pcs[i], "push", id, srcs[i]); code != 0 {
					t.Errorf("push %d: %s", i, e)
				}
			})
		}
		wg.Wait()
		got := walk(t, dst)
		if a, b := diffTrees(walk(t, srcs[0]), got), diffTrees(walk(t, srcs[1]), got); len(a) > 0 && len(b) > 0 {
			t.Fatalf("a mix of both trees:\n%v\n%v", a, b)
		}
	}
}

// A usual push uploads the change and runs one command.
func TestPushRequests(t *testing.T) {
	t.Parallel()
	s := newSyncServer(t)
	id, src, pc := s.add(), gitProject(t), t.TempDir()
	put(t, src, "big", strings.Repeat("x", 9<<20))
	s.must(pc, "push", id, src)
	for _, want := range []struct{ f, calls string }{{"two", "PUT files/raw,POST commands"}, {"two", "POST commands"}} {
		put(t, src, "f", want.f)
		s.calls = nil
		s.must(pc, "push", id, src)
		calls := slices.DeleteFunc(slices.Clone(s.calls), func(c string) bool { return strings.HasSuffix(c, "/attach") || strings.HasPrefix(c, "GET") })
		if got := strings.Join(calls, ","); got != want.calls {
			t.Fatalf("%s, want %s", got, want.calls)
		}
	}
}

// make must see a file that was edited while the last build ran.
func TestPushMtime(t *testing.T) {
	t.Parallel()
	s := newSyncServer(t)
	id, src, pc := s.add(), gitProject(t), t.TempDir()
	put(t, src, "Makefile", "out/r: f\n\tmkdir -p out; cp f out/r\n")
	s.must(pc, "exec", id, "--push", src, "--", "make -s; cat out/r")
	old := time.Now().Add(-time.Hour)
	put(t, src, "f", "new\n")
	os.Chtimes(filepath.Join(src, "f"), old, old)
	if out := s.must(pc, "exec", id, "--push", src, "--", "make -s; cat out/r"); out != "new\n" {
		t.Fatalf("stale build: %q", out)
	}
}
