package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/crowdvm/crowdvm/internal/gz"
)

// packFrom: a smaller upload is not worth asking the guest about.
const packFrom = 64 << 10

// Upload writes b to path in the sandbox (no size limit). It replaces the
// file only once all of it arrived, so a cut upload is simply sent again,
// for as long as patience (0: the client's). What shrinks travels as gzip.
func (c *Client) Upload(ctx context.Context, id, path string, b Blob, patience time.Duration) error {
	r := put(p("sandboxes", id, "files", "raw"), b)
	r.Query, r.Patience = url.Values{"path": {path}}, patience
	if b.Size() >= packFrom {
		first := make([]byte, min(b.Size(), 256<<10))
		if _, err := b.ReadAt(first, 0); (err == nil || err == io.EOF) && gz.Shrinks(first) && c.unpacks(ctx, id) {
			r.pack, r.Header = true, http.Header{"Content-Encoding": {"gzip"}}
		}
	}
	var ans struct {
		Size int64 `json:"size"`
	}
	if err := c.Do(ctx, r, &ans); err != nil || !r.pack || ans.Size == b.Size() {
		return err
	}
	// Somebody on the way took it for the file itself.
	c.packs.Store(id, false)
	r.pack, r.Header = false, nil
	return c.Do(ctx, r, nil)
}

// unpacks reports whether the sandbox's guest unpacks uploads. Older ones
// would store them packed.
func (c *Client) unpacks(ctx context.Context, id string) bool {
	if v, ok := c.packs.Load(id); ok {
		return v.(bool)
	}
	if _, err := c.StatFile(ctx, id, "/tmp"); err != nil {
		return false // the upload itself says what is wrong
	}
	v, ok := c.packs.Load(id)
	return ok && v.(bool)
}

// StatFile returns one entry; a missing path is a not_found error.
func (c *Client) StatFile(ctx context.Context, id, path string) (*FileEntry, error) {
	resp, err := c.send(ctx, get(p("sandboxes", id, "files", "info"), url.Values{"path": {path}}))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	c.packs.Store(id, gz.Accepted(resp.Header))
	e := &FileEntry{}
	return e, json.NewDecoder(resp.Body).Decode(e)
}

// Download streams the file at path; the caller closes the reader. After a cut
// it goes on where it was.
func (c *Client) Download(ctx context.Context, id, path string) (io.ReadCloser, error) {
	d := &download{ctx: ctx, c: c, id: id, path: path, to: -1}
	if err := d.open(); err != nil {
		return nil, err
	}
	return d, nil
}

type download struct {
	ctx      context.Context
	c        *Client
	id, path string
	tag      string // the version of the file; "": an older guest, which cannot go on after a cut
	pos, to  int64  // what is left; to is -1 until the guest said it
	body     io.ReadCloser
	heard    time.Time // when the last byte came
	err      error
}

func (d *download) open() error {
	q := url.Values{"path": {d.path}}
	if d.tag != "" {
		q.Set("etag", d.tag)
		q.Set("from", strconv.FormatInt(d.pos, 10))
		q.Set("to", strconv.FormatInt(d.to, 10))
	}
	r := get(p("sandboxes", d.id, "files", "raw"), q)
	r.Header = http.Header{"Accept-Encoding": {"gzip"}}
	resp, err := d.c.send(d.ctx, r)
	if err != nil {
		return err
	}
	d.body = unpacked(resp)
	if size, err := strconv.ParseInt(resp.Header.Get(gz.SizeHeader), 10, 64); err == nil && d.to < 0 {
		d.tag, d.to = resp.Header.Get(gz.TagHeader), size
	}
	if d.heard.IsZero() {
		d.heard = time.Now()
	}
	return nil
}

func (d *download) Read(b []byte) (int, error) {
	for wait := 0; ; wait++ {
		if d.err != nil {
			return 0, d.err
		}
		n, err := d.body.Read(b)
		d.pos += int64(n)
		if n > 0 {
			d.heard = time.Now()
		}
		if d.to >= 0 && d.pos > d.to {
			d.err = fmt.Errorf("the sandbox sent more than the %d bytes it announced", d.to)
			return 0, d.err
		}
		if err == io.EOF && d.pos < d.to {
			err = io.ErrUnexpectedEOF
		}
		if err == nil || n > 0 && err != io.EOF {
			return n, nil // an error comes again
		}
		if err == io.EOF || d.tag == "" || !linkError(err) || d.ctx.Err() != nil || time.Since(d.heard) > max(d.c.Patience, 10*time.Second) {
			d.err = err
			return n, err
		}
		d.body.Close()
		if wait > 0 {
			if d.err = d.c.doSleep(d.ctx, min(backoff(wait), outageRetry)); d.err != nil {
				return 0, d.err
			}
		}
		if d.err = d.open(); d.err != nil {
			return 0, d.err
		}
	}
}

func (d *download) Close() error { return d.body.Close() }

// unpacked is the body of an answer to a request that named gzip itself.
func unpacked(resp *http.Response) io.ReadCloser {
	if resp.Header.Get("Content-Encoding") == "gzip" {
		return gz.Reader(resp.Body)
	}
	return resp.Body
}

// blocks asks for the version, size and block sums of a sandbox's file. first
// is the sum of our copy's first block; size as in GET /files/blocks.
func (c *Client) blocks(ctx context.Context, id, path string, old io.ReaderAt, oldSize, size int64) (tag string, total int64, sums []byte, err error) {
	first, err := gz.Sums(old, min(oldSize, gz.SumBlock))
	if err != nil {
		return "", 0, nil, err
	}
	q := url.Values{"path": {path}, "first": {base64.StdEncoding.EncodeToString(first)}}
	setInt64(q, "size", size)
	var ans struct {
		Size int64  `json:"size"`
		Tag  string `json:"etag"`
		Sums []byte `json:"sums"`
	}
	if err := c.Do(ctx, get(p("sandboxes", id, "files", "blocks"), q), &ans); err != nil {
		return "", 0, nil, err
	}
	if want := (ans.Size + gz.SumBlock - 1) / gz.SumBlock * sha256.Size; ans.Size < 0 || int64(len(ans.Sums)) != want || !bytes.HasPrefix(ans.Sums, first) {
		return "", 0, nil, errNothingShared
	}
	return ans.Tag, ans.Size, ans.Sums, nil
}

var errNothingShared = errors.New("the two files share no beginning")

// SameFile reports whether path in the sandbox holds exactly b already.
func (c *Client) SameFile(ctx context.Context, id, path string, b Blob) bool {
	if b.Size() < gz.SumBlock {
		return false // sending it is as quick
	}
	_, size, sums, err := c.blocks(ctx, id, path, b, b.Size(), b.Size())
	if err != nil || size != b.Size() {
		return false
	}
	mine, err := gz.Sums(b, size)
	return err == nil && bytes.Equal(mine, sums)
}

// DownloadOver is Download for a file of which old may be an earlier version:
// blocks that are the same come from old. reused is their size. The caller
// keeps old open until it closes the reader.
func (c *Client) DownloadOver(ctx context.Context, id, path string, old Blob) (rc io.ReadCloser, reused int64, err error) {
	full := func() (io.ReadCloser, int64, error) {
		rc, err := c.Download(ctx, id, path)
		return rc, 0, err
	}
	if old.Size() < gz.SumBlock {
		return full()
	}
	tag, size, sums, err := c.blocks(ctx, id, path, old, old.Size(), 0)
	if err != nil {
		return full() // also a guest that does not know the call, or a file that is not there
	}
	mine, err := gz.Sums(old, min(size, old.Size()))
	if err != nil {
		return full()
	}
	const sum = sha256.Size
	same := func(i int) bool {
		return len(mine) >= (i+1)*sum && bytes.Equal(mine[i*sum:(i+1)*sum], sums[i*sum:(i+1)*sum])
	}
	o := &over{old: old, sums: sums}
	for i, n := 0, len(sums)/sum; i < n; {
		j, keep := i+1, same(i)
		for j < n && (same(j) == keep || !keep && j+2 < n && !(same(j+1) && same(j+2))) { // a short run is not worth a request
			j++
		}
		from, to := int64(i)*gz.SumBlock, min(int64(j)*gz.SumBlock, size)
		if keep {
			reused += to - from
			o.parts = append(o.parts, &kept{o: o, pos: from, to: to})
		} else {
			o.parts = append(o.parts, &download{ctx: ctx, c: c, id: id, path: path, tag: tag, pos: from, to: to})
		}
		i = j
	}
	return o, reused, nil
}

// over reads its parts one after the other.
type over struct {
	old   io.ReaderAt
	sums  []byte
	parts []io.ReadCloser
}

func (o *over) Read(b []byte) (int, error) {
	for len(o.parts) > 0 {
		if d, ok := o.parts[0].(*download); ok && d.body == nil {
			if err := d.open(); err != nil {
				return 0, err
			}
		}
		n, err := o.parts[0].Read(b)
		if err == io.EOF {
			o.parts[0].Close()
			o.parts, err = o.parts[1:], nil
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
	return 0, io.EOF
}

func (o *over) Close() error {
	if len(o.parts) > 0 {
		if d, ok := o.parts[0].(*download); !ok || d.body != nil {
			return o.parts[0].Close()
		}
	}
	return nil
}

// kept is a run of blocks of the old file. They are checked as they are read:
// somebody may write to that file meanwhile.
type kept struct {
	o       *over
	pos, to int64
	block   []byte
	left    []byte // of block
}

func (k *kept) Read(b []byte) (int, error) {
	if len(k.left) == 0 {
		if k.pos >= k.to {
			return 0, io.EOF
		}
		if k.block == nil {
			k.block = make([]byte, gz.SumBlock)
		}
		k.left = k.block[:min(gz.SumBlock, k.to-k.pos)]
		i := k.pos / gz.SumBlock * sha256.Size
		if _, err := io.ReadFull(io.NewSectionReader(k.o.old, k.pos, int64(len(k.left))), k.left); err != nil {
			return 0, err
		}
		if s := sha256.Sum256(k.left); !bytes.Equal(s[:], k.o.sums[i:i+sha256.Size]) {
			return 0, errors.New("the local file changed during the download; run it again")
		}
		k.pos += int64(len(k.left))
	}
	n := copy(b, k.left)
	k.left = k.left[n:]
	return n, nil
}

func (k *kept) Close() error { return nil }
