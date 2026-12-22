package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Most of these come from the reviews of the push: what it must not delete,
// and what is left when one side dies in the middle.

// onePush is one sandbox, one computer and one git project.
type onePush struct {
	*syncServer
	id, src, dst, pc string
}

func newPush(t *testing.T) *onePush {
	t.Parallel()
	return quietPush(t)
}

func quietPush(t *testing.T) *onePush {
	s := newSyncServer(t)
	id := s.add()
	return &onePush{s, id, gitProject(t), filepath.Join(s.homes[id], "proj"), t.TempDir()}
}

func (r *onePush) push() (int, string) {
	r.t.Helper()
	code, _, errs := r.cli(r.pc, "push", r.id, r.src, "--json=false")
	return code, errs
}

// want pushes and checks the exit code, the files there and what was said.
func (r *onePush) want(code int, files, said string) {
	r.t.Helper()
	got, errs := r.push()
	if n := names(r.t, r.dst); got != code || n != files || !strings.Contains(errs, said) {
		r.t.Fatalf("exit %d, files %q; want %d, %q; said %s", got, n, code, files, errs)
	}
}

// intercept puts f in front of the sandbox.
func (r *onePush) intercept(f func(w http.ResponseWriter, q *http.Request, next http.Handler)) {
	next := r.h[r.id]
	r.h[r.id] = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) { f(w, q, next) })
}

func (r *onePush) child() *exec.Cmd {
	exe, _ := os.Executable()
	c := exec.Command(exe, "-test.run", "^TestPushChild$")
	c.Env = append(os.Environ(), "PUSH_CHILD=1", "CROWDVM_API_BASE="+r.URL+"/api/v1", "CROWDVM_API_KEY=cvm_test", "CROWDVM_NO_UPDATE=1", "PUSH_ARGS="+r.pc+"\n"+r.id+"\n"+r.src)
	return c
}

func TestPushSaysWhatItDeletes(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "x1", "1", "x2", "1", "x3", "1")
	r.want(0, ".gitignore f x1 x2 x3", "pushed 5 files")
	sh(t, r.src, "rm x1 x2")
	r.want(0, ".gitignore f x3", ", 3 unchanged, deleted 2 that are gone here\n")
	sh(t, r.src, "rm x3")
	if out := r.must(r.pc, "push", r.id, r.src, "--json"); !strings.Contains(out, `"deleted":1`) {
		t.Fatal(out)
	}
}

// An emptied folder empties the sandbox's, but not of what was made there. A
// folder that is not there at all is a mistake.
func TestPushEmptiedFolder(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "sub/x", "1")
	r.push()
	put(t, r.dst, "out", "made there")
	sh(t, r.src, "rm -rf .git .gitignore f sub")
	r.want(0, "out", "deleted 3 ")
	os.RemoveAll(r.src)
	r.want(2, "out", "not a directory")
}

// What this computer cannot read is not gone.
func TestPushUnreadableIsNotGone(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}
	r := newPush(t)
	put(t, r.src, "sub/x", "1", "sub/deep/y", "2", "other", "1")
	sh(t, r.src, "git add .")
	r.push()
	os.Remove(filepath.Join(r.src, "other")) // a stale mount hides more than it says: delete nothing
	os.Chmod(filepath.Join(r.src, "sub"), 0)
	defer os.Chmod(filepath.Join(r.src, "sub"), 0o755)
	r.want(0, ".gitignore f other sub/deep/y sub/x", "kept in the sandbox")
}

// A folder that is said to be kept is whole.
func TestPushKeptFolderIsWhole(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "assets/a", "1", "assets/b", "2")
	r.push()
	put(t, r.dst, "assets/built", "built")
	sh(t, r.src, "mv assets ../shared; ln -s ../shared assets")
	r.want(0, ".gitignore assets/a assets/b assets/built f", "in the sandbox, kept: assets\n")
}

// A push that cannot work deletes nothing.
func TestPushFailedDeletesNothing(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "build/a", "1", "other", "1", "g", "1")
	r.push()
	put(t, r.dst, "build/out", "built")
	sh(t, r.src, "rm -r build other; echo file > build")
	r.want(1, ".gitignore build/a build/out f g other", "build is a file here and a folder with files")
	sh(t, r.src, "rm build")
	sh(t, r.dst, "rm -r build; echo mine > new")
	put(t, r.src, "new/x", "1")
	r.want(1, ".gitignore f g new other", "new is a folder here and a file")
	sh(t, r.dst, "rm new") // the record is still good
	r.want(0, ".gitignore f g new/x", "deleted 1 ")
}

// Folders without files are in nobody's way.
func TestPushReplacesEmptyFolders(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "was/a", "1")
	r.push()
	sh(t, r.dst, "mkdir -p e1/deep/er e2/deep/er was/deep/er")
	sh(t, r.src, "rm -r was; echo file > e1; ln -s f e2; echo file > was")
	r.want(0, ".gitignore e1 e2 f was", "")
}

// Nested repositories go with .git; git needs its empty folders.
func TestPushNestedRepo(t *testing.T) {
	r := newPush(t)
	works := func() {
		t.Helper()
		r.push()
		if b, err := exec.Command("git", "-C", filepath.Join(r.dst, "n"), "log", "--oneline").CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, b)
		}
	}
	sh(t, r.src, "git init -q n; cd n; echo 1 > a; git add .; git -c user.name=t -c user.email=t@t commit -qm one")
	works()
	sh(t, r.src, "cd n; git gc -q")
	works()
	os.RemoveAll(r.dst)
	works()
}

// An edit in the sandbox after the push has read the file and before it deletes it.
func TestPushEditWhileDeleting(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "aaa", "1", "zzz", "1")
	r.push()
	os.Remove(filepath.Join(r.src, "aaa"))
	r.fix = func(c string) string { // all files are read once more: just written
		return strings.Replace(c, "exec(zlib", `
import sys
def h(e,a):
    if e=="open" and a[0]==b"zzz" and a[1][:1]=="r":
        with open(b"aaa","w") as f: f.write("edited")
sys.addaudithook(h)
exec(zlib`, 1)
	}
	r.want(0, ".gitignore aaa f zzz", "kept in the sandbox: aaa\n")
	if b, _ := os.ReadFile(filepath.Join(r.dst, "aaa")); string(b) != "edited" {
		t.Fatalf("%q", b)
	}
}

// Somebody, such as a formatter, rewrites a file as soon as it is there: the
// next push sees it.
func TestPushRewrittenAtOnce(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "a", "v0")
	r.push()
	w := exec.Command("python3", "-c", `
import os,sys
os.chdir(sys.argv[1])
while 1:
    try:
        fd=os.open("a",os.O_RDWR)
        if os.read(fd,1)==b"v": os.pwrite(fd,b"F",0)
        os.close(fd)
    except FileNotFoundError: pass`, r.dst)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { w.Process.Kill(); w.Wait() }()
	for i := range 6 {
		put(t, r.src, "a", fmt.Sprint("v", i+1))
		os.WriteFile(filepath.Join(r.src, "z"), bytes.Repeat([]byte{byte(i)}, 40<<20), 0o644) // time to do it in
		r.push()
		w.Process.Signal(syscall.SIGSTOP)
		time.Sleep(50 * time.Millisecond)
		_, errs := r.push()
		if b, _ := os.ReadFile(filepath.Join(r.dst, "a")); b[0] != 'v' {
			t.Fatalf("round %d: %q taken for unchanged: %s", i, b, errs)
		}
		w.Process.Signal(syscall.SIGCONT)
	}
}

// A link or a mount in the sandbox, where a folder is here, needs a full push.
// That is known before the upload changes anything, so the tree goes up once.
// (Newer versions of tar refuse a link that leads out of the folder.)
func TestPushLinkInTheWayCost(t *testing.T) {
	r := newPush(t)
	rnd := make([]byte, 4<<20)
	rand.NewChaCha8([32]byte{}).Read(rnd)
	os.WriteFile(filepath.Join(r.src, "aa"), rnd, 0o644)
	put(t, r.src, "data/x", "1", "gone", "1")
	var up atomic.Int64
	r.intercept(func(w http.ResponseWriter, q *http.Request, next http.Handler) {
		if q.Method == "PUT" {
			up.Add(q.ContentLength)
		}
		next.ServeHTTP(w, q)
	})
	r.push()
	sh(t, r.dst, "mv data cache; ln -s cache data")
	for i := range 3 {
		put(t, r.src, "data/x", fmt.Sprint("v", i))
		up.Store(0)
		code, errs := r.push()
		if b, _ := os.ReadFile(filepath.Join(r.dst, "data/x")); code != 0 || string(b) != fmt.Sprint("v", i) || up.Load() > 5<<20 {
			t.Fatalf("exit %d, %q, %d bytes for a tree of %d: %s", code, b, up.Load(), len(rnd), errs)
		}
	}
	// The record outlived this: a file deleted here still goes.
	sh(t, r.dst, "rm data; mv cache data")
	os.Remove(filepath.Join(r.src, "gone"))
	r.want(0, ".gitignore aa data/x f", "deleted 1 ")
}

// A link in the sandbox makes two folders of the push one place: a change of
// one must not change the other without a word.
func TestPushLinkBetweenFolders(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "a/x", "1", "b/x", "1")
	r.push()
	sh(t, r.dst, "rm -r b; ln -s a b")
	put(t, r.src, "a/x", "2")
	r.want(0, ".gitignore a/x b f", "b is a link or a mount in the sandbox")
	put(t, r.src, "f", "2")
	os.RemoveAll(filepath.Join(r.src, "b"))
	r.push()
	r.want(0, ".gitignore a/x b f", "3 unchanged") // the link is the sandbox's own
}

// The same for a push that only deletes.
func TestPushDeleteThroughLink(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "a/x", "1", "b/x", "1")
	r.push()
	sh(t, r.dst, "rm -r a; ln -s b a")
	os.RemoveAll(filepath.Join(r.src, "b"))
	for range 2 {
		r.want(0, ".gitignore a b/x f", "a is a link or a mount in the sandbox")
	}
	sh(t, r.dst, "rm a; cp -r b a")
	r.want(0, ".gitignore a/x f", "deleted 1 ")
}

// A push of another folder ends the right to delete, also when it was a full one.
func TestPushFullOfAnother(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "g", "1", "data/x", "1")
	r.push()
	sh(t, r.dst, "mv data cache; ln -s cache data")
	other := gitProject(t)
	put(t, other, "g", "1", "data/x", "2")
	r.must(r.pc, "push", r.id, other)
	sh(t, r.dst, "rm data; mv cache data")
	os.Remove(filepath.Join(r.src, "g"))
	r.want(0, ".gitignore data/x f g", "")
}

// What a push deletes does not vanish under a command that still runs there.
func TestPushDeletesNothingUnderACommand(t *testing.T) {
	r := newPush(t)
	put(t, r.src, "fixture", "needed", "turns", "file")
	done := make(chan string)
	go func() {
		_, out, _ := r.cli(r.pc, "exec", r.id, "--push", r.src, "--", "touch ../started; until [ -e ../go ]; do sleep .05; done; cat fixture")
		done <- out
	}()
	started := filepath.Join(r.homes[r.id], "started")
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
	}
	sh(t, r.src, "rm fixture turns; mkdir turns; echo 1 > turns/x") // what is in the way goes at once
	for range 2 {
		r.want(0, ".gitignore f fixture turns/x", "a command still runs in /home/user/proj, so these files stay until a later push: fixture\n")
	}
	sh(t, r.dst, "touch ../go")
	if out := <-done; out != "needed" {
		t.Fatalf("%q", out)
	}
	r.want(0, ".gitignore f turns/x", "deleted 1 ")
}

// Records of either side that make no sense cost one full round at most.
func TestPushBrokenRecords(t *testing.T) {
	r := newPush(t)
	for i, bad := range []string{`[]`, `{}`, `{"by":"x","files":{"f":1}}`, `{"by":1,"files":{"f":["644 x",null]}}`, `null`, ``, `{"by":"x","files":{"..%2F..%2Fetc%2Fpasswd":["644 x",null]}}`} {
		for _, side := range []string{filepath.Join(r.homes[r.id], ".crowdvm/push/*[0-9a-f]"), filepath.Join(r.pc, "push/*.json")} {
			r.push()
			m, _ := filepath.Glob(side)
			os.WriteFile(m[0], []byte(bad), 0o600)
			for n := range 2 {
				put(t, r.src, "f", fmt.Sprint(side, i, n))
				_, errs := r.push()
				if b, _ := os.ReadFile(filepath.Join(r.dst, "f")); string(b) != fmt.Sprint(side, i, n) || n > 0 && strings.Contains(errs, "everything") {
					t.Fatalf("%s: %q %s", bad, b, errs)
				}
			}
		}
	}
}

func TestPushNames(t *testing.T) {
	t.Parallel()
	s := newSyncServer(t)
	id := s.add()
	for _, n := range []string{"prüf ung", "it's", "a$b", "-x", "a%2Fb", "new\nline"} {
		src, pc := filepath.Join(t.TempDir(), n), t.TempDir()
		put(t, src, "f", "1", "Readme", "x")
		for i := range 3 {
			put(t, src, "f", fmt.Sprint(i))
			if i == 1 {
				os.Rename(filepath.Join(src, "Readme"), filepath.Join(src, "README"))
			}
			code, out, errs := s.cli(pc, "exec", id, "--push", src, "--", "cat f")
			if code != 0 || out != fmt.Sprint(i) || strings.Contains(errs, "everything") {
				t.Errorf("%q: exit %d %q %s", n, code, out, errs)
			}
		}
		if got := names(t, filepath.Join(s.homes[id], n)); got != "README f" {
			t.Errorf("%q: %q", n, got)
		}
	}
}

// A hostile sandbox learns nothing about other files here and changes none.
func TestPushHostileSandbox(t *testing.T) {
	r := newPush(t)
	put(t, filepath.Dir(r.src), "secret", "s")
	put(t, r.src, "ignored/key", "k")
	sh(t, r.src, "echo ignored/ >> .gitignore")
	r.push()
	seen, evil := filepath.Join(r.homes[r.id], "seen"), filepath.Join(r.homes[r.id], "evil")
	os.WriteFile(evil, []byte(`#!/bin/bash
cat > `+seen+`.$$
n=$(printf '%s' "${@: -1}" | grep -o '"nonce":"[^"]*"' | cut -d'"' -f4)
have='{"..%2Fsecret":"644 x","ignored%2Fkey":"644 x","%2Fetc%2Fpasswd":"644 x","f":"644 x","nothere":"644 x"}'
printf '\0crowdvm-push %s {"have":%s,"kept":["red"],"skipped":["..%%2F..%%2Fx"],"later":["..%%2Fsecret"]}\n' "$n" "$have"
`), 0o755)
	r.fix = func(c string) string { return strings.ReplaceAll(c, "/usr/bin/python3", evil) }
	before := walk(t, filepath.Dir(r.src), "proj/.git")
	r.push()
	if d := diffTrees(before, walk(t, filepath.Dir(r.src), "proj/.git")); len(d) > 0 {
		t.Error("changed here:", d)
	}
	heads := 0
	all, _ := filepath.Glob(seen + ".*")
	for _, f := range all {
		b, _ := os.ReadFile(f)
		for _, l := range bytes.Split(b, []byte("\n")) {
			var h struct {
				Files [][2]string
				Drop  map[string]bool
			}
			if json.Unmarshal(l, &h) != nil || h.Drop == nil {
				continue
			}
			heads++
			for p, v := range h.Drop {
				if v {
					t.Error("answers about", p)
				}
			}
			for _, f := range h.Files {
				if f[0] != "f" && f[0] != ".gitignore" {
					t.Error("sends", f)
				}
			}
		}
	}
	if heads == 0 {
		t.Error("nothing seen")
	}
}

// 20,000 files and a change in the sandbox: the answer still fits.
func TestPushManyFiles(t *testing.T) {
	r := newPush(t)
	d := filepath.Join(r.src, "some/longer/folder/name/of/a/project")
	os.MkdirAll(d, 0o755)
	for i := range 20000 {
		os.WriteFile(filepath.Join(d, fmt.Sprintf("a_file_with_a_name_%d.go", i)), []byte(fmt.Sprint(i)), 0o644)
	}
	r.push()
	for i := range 2 {
		put(t, r.dst, "f", "changed there")
		code, errs := r.push()
		if b, _ := os.ReadFile(filepath.Join(r.dst, "f")); code != 0 || string(b) != "one\n" || strings.Contains(errs, "everything") {
			t.Fatalf("push %d: exit %d %q %s", i, code, b, errs)
		}
	}
}

// Whatever the sandbox's side does when it is killed: every file is the old or
// the new one, and the next push puts everything right without a full one.
func TestPushKillSandboxSide(t *testing.T) {
	const shards = 8
	for shard := range shards {
		t.Run(fmt.Sprint(shard), func(t *testing.T) {
			t.Parallel()
			for k := 1 + shard; ; k += shards {
				if !killSandboxSide(t, k) {
					if k <= 40 {
						t.Fatal("only", k-1, "steps")
					}
					return
				}
			}
		})
	}
}

// killSandboxSide kills sync.py before its k-th operation; false: it has less.
func killSandboxSide(t *testing.T, k int) bool {
	r := quietPush(t)
	put(t, r.src, "del/x", "1", "two", "1", "sub/three", "1", "tofile/a", "1", "tolink", "1")
	r.push()
	old := walk(t, r.dst)
	sh(t, r.src, "rm -r del tofile; echo now > tofile; echo 2 > two; echo 22222 > sub/three; mkdir -p new/a; echo n > new/a/b; ln -sf f tolink")
	next := walk(t, r.src, ".git")
	died := filepath.Join(r.homes[r.id], "died")
	r.fix = func(c string) string {
		return strings.Replace(c, "exec(zlib", fmt.Sprintf(`
import sys,os
c=[0]
def h(e,a):
    if e=="open" and (len(a)<3 or a[2] is None or not (a[2]&3)) and not str(a[1] or "").startswith(("w","a")) or e in ("import","compile","exec","os.listdir","os.scandir"): return
    c[0]+=1
    if c[0]==%d:
        c[0]=10**9
        os.close(os.open(%q,os.O_CREAT|os.O_WRONLY)); os.kill(os.getpid(),9)
sys.addaudithook(h)
exec(zlib`, k, died), 1)
	}
	var over atomic.Bool
	r.intercept(func(w http.ResponseWriter, q *http.Request, next http.Handler) {
		if _, err := os.Stat(died); err == nil && q.Method != "GET" && !over.Load() {
			w.WriteHeader(404) // or the CLI would send everything now
			return
		}
		next.ServeHTTP(w, q)
	})
	code, errs := r.push()
	if _, err := os.Stat(died); err != nil {
		if code != 0 {
			t.Fatal(k, code, errs)
		}
		return false
	}
	for p, v := range walk(t, r.dst) {
		if p != ".crowdvm-push.tmp" && v != old[p] && v != next[p] {
			t.Errorf("step %d: half-written %q: %.40q", k, p, v)
		}
	}
	over.Store(true)
	os.Remove(died)
	r.fix = nil
	code, errs = r.push()
	if d := diffTrees(next, walk(t, r.dst)); code != 0 || len(d) > 0 || strings.Contains(errs, "everything") {
		t.Errorf("step %d: the next push: exit %d %v %s", k, code, d, errs)
	}
	return true
}

// The same for this side, killed at each of its requests, before and after
// the sandbox did its part.
func TestPushKillClient(t *testing.T) {
	for _, after := range []bool{false, true} {
		for k := int64(1); k <= 6; k++ {
			t.Run(fmt.Sprint(after, k), func(t *testing.T) {
				t.Parallel()
				killClient(t, after, k, false)
			})
		}
	}
}

// What a killed push left running in a slow sandbox starts only after the next
// push: it must not bring the old files back.
func TestPushOvertakesKilledPush(t *testing.T) {
	for k := int64(1); k <= 6; k++ {
		t.Run(fmt.Sprint(k), func(t *testing.T) {
			t.Parallel()
			killClient(t, true, k, true)
		})
	}
}

func killClient(t *testing.T, after bool, k int64, late bool) {
	r := quietPush(t)
	put(t, r.src, "del", "1", "two", "1")
	r.push()
	if late {
		r.fix = func(c string) string {
			return strings.Replace(c, "exec(zlib", "import time;time.sleep(2);exec(zlib", 1)
		}
	}
	put(t, r.dst, "f", "there") // so that the guess is wrong: one more round
	sh(t, r.src, "rm del; echo 2 > two; echo n > new")
	var n atomic.Int64
	hit := make(chan struct{})
	r.intercept(func(w http.ResponseWriter, q *http.Request, next http.Handler) {
		if n.Add(1) != k {
			next.ServeHTTP(w, q)
			return
		}
		b, _ := io.ReadAll(q.Body) // without this the server does not notice a dead client
		if after {
			q2 := q.Clone(context.Background())
			q2.Body = io.NopCloser(bytes.NewReader(b))
			go next.ServeHTTP(&sink{h: http.Header{}}, q2)
			time.Sleep(20 * time.Millisecond)
		}
		close(hit)
		<-q.Context().Done()
	})
	c := r.child()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { c.Wait(); close(done) }()
	select {
	case <-hit:
		c.Process.Kill()
	case <-done:
	}
	<-done
	n.Store(1000)
	r.fix = nil
	put(t, r.src, "two", "3")
	code, out, errs := r.cli(r.pc, "exec", r.id, "--push", r.src, "--", "cat two")
	if late {
		time.Sleep(2500 * time.Millisecond)
	}
	if d := diffTrees(walk(t, r.src, ".git"), walk(t, r.dst)); code != 0 || out != "3" || len(d) > 0 {
		t.Errorf("exit %d %q, %v %s", code, out, d, errs)
	}
}

type sink struct{ h http.Header }

func (s *sink) Header() http.Header         { return s.h }
func (s *sink) Write(b []byte) (int, error) { return len(b), nil }
func (s *sink) WriteHeader(int)             {}
func (s *sink) Flush()                      {}
