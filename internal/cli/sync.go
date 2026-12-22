package cli

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crowdvm/crowdvm/internal/client"
)

// A push sends only what the sandbox lacks. This computer remembers what each
// folder pushed where (<config dir>/push), and sync.py, run by the sandbox's
// python3, checks that guess against the files there before it changes any.
// The result is that of unpacking the whole tree, except that files this
// folder pushed and does not have any more go too, if nobody changed them.
// Whenever that does not work, uploadTree sends everything.

//go:embed sync.py
var syncPy []byte

var syncCommand = func() string {
	var buf bytes.Buffer
	z, _ := zlib.NewWriterLevel(&buf, zlib.BestCompression)
	z.Write(syncPy)
	z.Close()
	return `/usr/bin/python3 -I -c 'import zlib,base64;exec(zlib.decompress(base64.b64decode("` +
		base64.StdEncoding.EncodeToString(buf.Bytes()) + `")))' `
}()

// tree maps the %-encoded paths of files and links to "<mode> <sha256>" or
// "link <sha256 of the target>".
type tree map[string]string

func (t tree) id() string {
	lines := make([]string, 0, len(t))
	for p, e := range t {
		lines = append(lines, p+"\x00"+e+"\n")
	}
	slices.Sort(lines)
	return hash(lines...)
}

func hash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		io.WriteString(h, p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// pushMemory is what one local folder last pushed to one folder of a sandbox.
type pushMemory struct {
	By    string `json:"by"` // names the local folder to the sandbox
	Files tree   `json:"files"`
}

type syncReply struct {
	Have    tree     `json:"have"`    // the tree was not as expected: what is there
	At      int64    `json:"at"`      // with Have: a push with this time was there before
	Kept    []string `json:"kept"`    // not in this push any more, but not deleted
	Skipped []string `json:"skipped"` // links here, folders with files there
	Later   []string `json:"later"`   // to delete once no command runs there
	Deleted int      `json:"deleted"`
	Busy    bool     `json:"busy"`
	Error   string   `json:"error"`
	Final   bool     `json:"final"` // sending everything would fail too
}

// scanTree lists the files and links to push from dir and reads them all.
func (a *App) scanTree(dir string) ([]pushFile, tree, error) {
	list, err := a.pushFiles(dir)
	if err != nil {
		return nil, nil, err
	}
	var files []pushFile
	for _, f := range list {
		// Only a submodule or a nested repository is a folder in the list.
		err := filepath.WalkDir(filepath.Join(dir, filepath.FromSlash(f.rel)), func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() && d.Name() == ".git" {
				return errors.New("a repository in the folder") // git needs its empty folders too: only the full push has them
			}
			if err != nil || d.IsDir() {
				return err
			}
			if d.Type()&^os.ModeSymlink != 0 {
				fmt.Fprintf(a.Err, "warning: skipping %s (not a regular file, directory or symlink)\n", p)
				return nil
			}
			rel, _ := filepath.Rel(dir, p)
			files = append(files, pushFile{rel: filepath.ToSlash(rel), gitMode: f.gitMode})
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	entries, errs := make([]string, len(files)), make([]error, len(files))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < len(files); i = int(next.Add(1)) - 1 {
				entries[i], errs[i] = readEntry(filepath.Join(dir, filepath.FromSlash(files[i].rel)), files[i].gitMode)
			}
		})
	}
	wg.Wait()
	t := tree{}
	for i, f := range files {
		if errs[i] != nil {
			return nil, nil, errs[i]
		}
		t[url.PathEscape(f.rel)] = entries[i]
	}
	return files, t, nil
}

func readEntry(full string, gitMode int64) (string, error) {
	st, err := os.Lstat(full)
	if err != nil {
		return "", err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(full)
		return "link " + hash(filepath.ToSlash(link)), err
	}
	f, err := os.Open(full)
	if err != nil {
		return "", err
	}
	defer f.Close()
	mode := st.Mode().Perm() &^ 0o022 // as tar unpacks it
	if gitMode == 0o100755 {          // for Windows; the full push does it everywhere
		mode |= 0o111
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	return fmt.Sprintf("%o %x", mode, h.Sum(nil)), err
}

// pack returns the upload that turns have into t. A file that changes
// meanwhile goes as it was packed, and t says so. mine is what this folder
// pushed before: only of that something may be deleted.
func pack(dir string, files []pushFile, t, have, mine tree) (body []byte, n int, size int64, err error) {
	var changed []pushFile
	for _, f := range files {
		if p := url.PathEscape(f.rel); have[p] != t[p] {
			changed = append(changed, f)
		}
	}
	list := make([][2]string, len(changed))
	for i, f := range changed {
		p := url.PathEscape(f.rel)
		list[i] = [2]string{p, t[p]}
	}
	drop := map[string]bool{}
	lstat, unsure := lstatIn(dir), false
	gone := func(rel string) bool {
		st, err := lstat(rel)
		unsure = unsure || err != nil && !errors.Is(err, fs.ErrNotExist)
		return err != nil || st.IsDir()
	}
	for _, old := range []tree{have, mine} {
		for p := range old {
			if _, ok := t[p]; !ok {
				rel, _ := url.PathUnescape(p)
				// What is still here, git ignores now. The sandbox gets
				// no answer about paths this folder never pushed.
				drop[p] = mine[p] != "" && gone(rel)
			}
		}
	}
	if unsure { // no rights, a stale mount: what cannot be read is not gone
		for p := range drop {
			drop[p] = false
		}
	}
	head := func() []byte {
		b, _ := json.Marshal(map[string]any{"id": t.id(), "files": list, "drop": drop})
		return append(b, '\n')
	}
	buf, sums := bytes.NewBuffer(head()), map[string]string{}
	if n, size, err = writeTarGz(buf, dir, changed, "", sums); err != nil {
		return nil, 0, 0, err
	}
	for i, f := range changed {
		if sum := sums[f.rel]; sum != "" {
			mode, _, _ := strings.Cut(list[i][1], " ")
			list[i][1] = mode + " " + sum
			t[list[i][0]] = list[i][1]
		}
	}
	copy(buf.Bytes(), head()) // other hashes, same length: no second copy of a large archive
	return buf.Bytes(), n, size, nil
}

// lstatIn returns an Lstat for paths below dir that follows no links.
func lstatIn(dir string) func(rel string) (fs.FileInfo, error) {
	folders := map[string]error{".": nil}
	var lstat func(rel string) (fs.FileInfo, error)
	lstat = func(rel string) (fs.FileInfo, error) {
		d := path.Dir(rel)
		err, known := folders[d]
		if !known {
			var st fs.FileInfo
			if st, err = lstat(d); err == nil && !st.IsDir() {
				err = fs.ErrNotExist
			}
			folders[d] = err
		}
		if err != nil {
			return nil, err
		}
		return os.Lstat(filepath.Join(dir, filepath.FromSlash(rel)))
	}
	return lstat
}

type pushed struct {
	files, unchanged, deleted int
	bytes                     int64
}

// pushChanges brings the sandbox folder `to` in line with dir. It returns nil
// when only a full push can do that, or tell what is wrong.
func (a *App) pushChanges(ctx context.Context, c *client.Client, id, dir, to string) (*pushed, error) {
	files, t, err := a.scanTree(dir)
	if err != nil {
		return nil, nil
	}
	memory := filepath.Join(a.configDir(), "push", hash(c.BaseURL, "\x00", id, "\x00", to, "\x00", dir)[:24]+".json")
	mem := pushMemory{}
	if b, err := os.ReadFile(memory); err != nil || json.Unmarshal(b, &mem) != nil || mem.By == "" {
		mem = pushMemory{By: client.NewIdempotencyKey()}
		a.rememberPush(memory, mem) // before anything is sent: the next push must know this one if it is killed
	}
	have := mem.Files
	if have == nil {
		have = t // the answer tells what is there, or that sync.py cannot run, before anything is sent
	}
	var after int64
	for range 4 {
		body, n, size, err := pack(dir, files, t, have, mem.Files)
		if err != nil {
			return nil, nil
		}
		rep, why, err := a.sync(ctx, c, id, to, mem.By, max(time.Now().UnixNano(), after+1), body, n == 0)
		switch {
		case err != nil:
			return nil, err
		case rep == nil:
			fmt.Fprintf(a.Err, "cannot send only the changes (%s): sending everything\n", why)
			return nil, nil
		case rep.Have != nil:
			have, after = rep.Have, rep.At
			continue
		}
		a.tellPaths("not in this push any more, kept in the sandbox", rep.Kept)
		a.tellPaths("a link here but a folder with files in the sandbox, kept", rep.Skipped)
		a.tellPaths("a command still runs in "+to+", so these files stay until a later push", rep.Later)
		for _, p := range rep.Skipped {
			delete(t, p)
		}
		for _, p := range rep.Later {
			t[p] = mem.Files[p]
		}
		a.rememberPush(memory, pushMemory{By: mem.By, Files: t})
		return &pushed{n, len(files) - n, rep.Deleted, size}, nil
	}
	return nil, nil
}

// busyLimit is how long a push waits for others to the same folder.
var busyLimit = 2 * time.Minute // a var for the test

// sync runs sync.py on body. No reply: it cannot run there, why says the reason.
func (a *App) sync(ctx context.Context, c *client.Client, id, to, by string, at int64, body []byte, listOnly bool) (rep *syncReply, why string, err error) {
	nonce := client.NewIdempotencyKey()[:12]
	arg, _ := json.Marshal(map[string]any{"to": to, "by": by, "at": at, "nonce": nonce})
	var input, after string
	var startWithin time.Duration
	if listOnly && len(body) <= 32<<10 {
		input = "echo " + base64.StdEncoding.EncodeToString(body) + " | base64 -d"
	} else { // file contents never go into the command: the history shows it
		parts, err := uploadParts(ctx, c, id, "/tmp/crowdvm-push-"+nonce, bytes.NewReader(body))
		if err != nil {
			return nil, "", err
		}
		startWithin = c.Patience
		input, after = "cat "+parts, "; rc=$?; [ $rc = 75 ] || rm -f "+parts+"; exit $rc"
	}
	command := "# crowdvm push\n" + input + " | " + syncCommand + shellQuote(string(arg)) + after
	for start := time.Now(); ; {
		res, err := a.remote(ctx, c, id, command, startWithin)
		if err != nil {
			return nil, "", err
		}
		rep = &syncReply{}
		if _, line, ok := strings.Cut(res.Stdout, "\x00crowdvm-push "+nonce+" "); !ok || json.NewDecoder(strings.NewReader(line)).Decode(rep) != nil {
			why, _, _ := strings.Cut(strings.TrimSpace(res.Stderr), "\n")
			return nil, firstNonEmpty(why, "no answer from the check in the sandbox"), nil
		}
		switch {
		case rep.Final:
			return nil, "", fmt.Errorf("push to %s: %s", to, rep.Error)
		case rep.Error != "":
			return nil, rep.Error, nil
		case !rep.Busy:
			return rep, "", nil
		case time.Since(start) > busyLimit:
			_, _ = a.remote(ctx, c, id, "rm -f /tmp/crowdvm-push-"+nonce+".*", 0)
			return nil, "", fmt.Errorf("another push to %s is still running after %s", to, shortDur(busyLimit))
		}
		fmt.Fprintf(a.Err, "waiting for another push to %s\n", to)
	}
}

func (a *App) tellPaths(what string, paths []string) {
	if len(paths) == 0 {
		return
	}
	slices.Sort(paths)
	more := ""
	if n := len(paths) - 3; n > 0 {
		paths, more = paths[:3], fmt.Sprintf(" and %d more", n)
	}
	list, _ := url.PathUnescape(strings.Join(paths, ", "))
	fmt.Fprintf(a.Err, "%s: %s%s\n", what, list, more)
}

func (a *App) rememberPush(file string, m pushMemory) {
	b, _ := json.Marshal(m)
	if os.MkdirAll(filepath.Dir(file), 0o700) != nil || writeFileAtomic(file, b, 0o600) != nil {
		return
	}
	old, _ := filepath.Glob(filepath.Join(filepath.Dir(file), "*.json"))
	for _, f := range old {
		if st, err := os.Stat(f); err == nil && time.Since(st.ModTime()) > 14*24*time.Hour {
			os.Remove(f)
		}
	}
}
