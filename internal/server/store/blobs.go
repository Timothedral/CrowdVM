package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Blob kinds.
const (
	BlobImage    = "image"
	BlobSnapshot = "snapshot"
)

// ErrBlobNotFound is returned for missing blobs.
var ErrBlobNotFound = errors.New("blob not found")

// ErrChecksum is returned when an upload does not match its declared sha256.
var ErrChecksum = errors.New("sha256 mismatch")

// ErrBlobStoreFull means an upload would consume the store's free-space reserve.
var ErrBlobStoreFull = errors.New("server blob store is full")

const blobReserveBytes = 1 << 30

// spareReserve is what uploads that can wait leave free on a disk of total
// bytes: 5 %, from 1 to 20 GiB. The disk is often not only ours, and a stop or a
// save finds room below it.
func spareReserve(total uint64) int64 {
	return max(blobReserveBytes, int64(min(total/20, 20<<30)))
}

// DiskSpace is the disk's free space and size (tests replace it).
var DiskSpace = diskSpace

// Upload is the room one upload has on the disk, from Reserve until Close.
type Upload struct {
	b    *Blobs
	dir  string
	keep int64 // stays free
	left int64 // still to write
	seen int64 // written since the disk was last checked
}

// Reserve makes room for an upload of size bytes, or refuses it with
// ErrBlobStoreFull: 1 GiB stays free for the database and other writes, more
// (spareReserve) when the upload can wait, and so does what the uploads in
// progress still have to write.
func (b *Blobs) Reserve(kind string, size int64, canWait bool) (*Upload, error) {
	p, err := b.path(kind, "x")
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	n, total, err := DiskSpace(dir)
	if err != nil {
		return nil, err
	}
	keep := int64(blobReserveBytes)
	if canWait {
		keep = spareReserve(total)
	}
	if have := int64(n) - keep - b.reserved; size > have {
		return nil, fmt.Errorf("%w: %.2f GiB free, upload needs %.2f GiB (%.3g GiB reserve, %.2f GiB promised to other uploads)",
			ErrBlobStoreFull, float64(n)/(1<<30), float64(size)/(1<<30), float64(keep)/(1<<30), float64(b.reserved)/(1<<30))
	}
	b.reserved += size
	return &Upload{b: b, dir: dir, keep: keep, left: size}, nil
}

// Close gives back what the upload did not write.
func (u *Upload) Close() { u.take(u.left) }

func (u *Upload) take(n int64) {
	u.b.mu.Lock()
	u.left -= n
	u.b.reserved -= n
	u.b.mu.Unlock()
}

// Write counts the bytes of an upload before they go to the disk. It ends an
// upload that is longer than announced, and any upload while something else
// (this disk is not only ours) eats the space that is kept free.
func (u *Upload) Write(p []byte) (int, error) {
	n := int64(len(p))
	if n > u.left {
		return 0, fmt.Errorf("%w: the upload is longer than announced", ErrChecksum)
	}
	if u.seen += n; u.seen >= 16<<20 {
		u.seen = 0
		if f, _, err := DiskSpace(u.dir); err == nil && int64(f) < u.keep {
			return 0, fmt.Errorf("%w: %.2f GiB free (%.3g GiB reserve)", ErrBlobStoreFull, float64(f)/(1<<30), float64(u.keep)/(1<<30))
		}
	}
	u.take(n)
	return len(p), nil
}

var blobIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// Blobs stores immutable files under Dir/<kind>/<id> with a sidecar
// <id>.sha256 holding the hex digest.
type Blobs struct {
	Dir string

	mu       sync.Mutex
	reserved int64 // what the uploads in progress still have to write
}

// BlobInfo describes a stored blob.
type BlobInfo struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Path   string `json:"-"`
}

// ValidKind reports whether kind is a blob kind.
func ValidKind(kind string) bool { return kind == BlobImage || kind == BlobSnapshot }

func (b *Blobs) path(kind, id string) (string, error) {
	if !ValidKind(kind) || !blobIDRe.MatchString(id) || strings.HasPrefix(id, ".") {
		return "", fmt.Errorf("invalid blob %s/%s", kind, id)
	}
	return filepath.Join(b.Dir, kind, id), nil
}

// Put streams r into the store. When wantSHA is non-empty the upload is
// rejected (ErrChecksum) unless it matches. Existing blobs are replaced. room
// is the upload's space from Reserve (nil: not checked). The file and its
// checksum are on the disk before the blob appears under its name, so a blob
// that exists is whole, also after a power cut.
func (b *Blobs) Put(kind, id string, r io.Reader, wantSHA string, room *Upload) (BlobInfo, error) {
	p, err := b.path(kind, id)
	if err != nil {
		return BlobInfo{}, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return BlobInfo{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".upload-*")
	if err != nil {
		return BlobInfo{}, diskErr(err)
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	w := io.MultiWriter(tmp, h)
	if room != nil {
		w = io.MultiWriter(room, tmp, h)
	}
	n, err := io.Copy(w, r)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return BlobInfo{}, diskErr(err)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if wantSHA != "" && !strings.EqualFold(wantSHA, sum) {
		return BlobInfo{}, fmt.Errorf("%w: got %s want %s", ErrChecksum, sum, wantSHA)
	}
	if err := writeSync(p+".sha256", []byte(sum)); err != nil {
		return BlobInfo{}, diskErr(err)
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return BlobInfo{}, diskErr(err)
	}
	if d, err := os.Open(filepath.Dir(p)); err == nil { // best effort: not every system can
		_ = d.Sync()
		d.Close()
	}
	return BlobInfo{Kind: kind, ID: id, Size: n, SHA256: sum, Path: p}, nil
}

func writeSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// diskErr turns "no space left" into ErrBlobStoreFull.
func diskErr(err error) error {
	if isDiskFull(err) {
		return fmt.Errorf("%w: %v", ErrBlobStoreFull, err)
	}
	return err
}

// Stat returns the blob's info or ErrBlobNotFound.
func (b *Blobs) Stat(kind, id string) (BlobInfo, error) {
	p, err := b.path(kind, id)
	if err != nil {
		return BlobInfo{}, ErrBlobNotFound
	}
	fi, err := os.Stat(p)
	if err != nil {
		return BlobInfo{}, ErrBlobNotFound
	}
	sum, _ := os.ReadFile(p + ".sha256")
	return BlobInfo{Kind: kind, ID: id, Size: fi.Size(), SHA256: strings.TrimSpace(string(sum)), Path: p}, nil
}

// Delete removes a blob (no error when missing).
func (b *Blobs) Delete(kind, id string) error {
	p, err := b.path(kind, id)
	if err != nil {
		return err
	}
	_ = os.Remove(p + ".sha256")
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// List returns the blobs of a kind.
func (b *Blobs) List(kind string) ([]BlobInfo, error) {
	ents, err := os.ReadDir(filepath.Join(b.Dir, kind))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []BlobInfo
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || strings.HasPrefix(n, ".") || strings.HasSuffix(n, ".sha256") {
			continue
		}
		if bi, err := b.Stat(kind, n); err == nil {
			out = append(out, bi)
		}
	}
	return out, nil
}

// CleanTemp removes partial uploads (".upload-*") older than maxAge: files a
// server crash left behind mid-upload. 0 removes all (at start no upload runs).
func (b *Blobs) CleanTemp(maxAge time.Duration) int {
	n := 0
	for _, kind := range []string{BlobImage, BlobSnapshot} {
		p, err := b.path(kind, "x")
		if err != nil {
			continue
		}
		ents, _ := os.ReadDir(filepath.Dir(p))
		for _, e := range ents {
			if !strings.HasPrefix(e.Name(), ".upload-") {
				continue
			}
			if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) >= maxAge {
				if os.Remove(filepath.Join(filepath.Dir(p), e.Name())) == nil {
					n++
				}
			}
		}
	}
	return n
}
