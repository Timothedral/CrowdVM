package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Partial uploads a server crash left behind are removed (sonnet-18 B2);
// complete blobs and fresh partial uploads stay.
func TestCleanTemp(t *testing.T) {
	b := &Blobs{Dir: t.TempDir()}
	if _, err := b.Put(BlobSnapshot, "snap_keep", strings.NewReader("data"), "", nil); err != nil {
		t.Fatal(err)
	}
	p, _ := b.path(BlobSnapshot, "x")
	dir := filepath.Dir(p)
	old, fresh := filepath.Join(dir, ".upload-old"), filepath.Join(dir, ".upload-fresh")
	os.WriteFile(old, []byte("partial"), 0o600)
	os.WriteFile(fresh, []byte("partial"), 0o600)
	past := time.Now().Add(-2 * time.Hour)
	os.Chtimes(old, past, past)
	if n := b.CleanTemp(time.Hour); n != 1 {
		t.Fatalf("removed %d, want 1", n)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("stale partial upload kept")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("fresh partial upload removed")
	}
	if b.CleanTemp(0) != 1 {
		t.Fatal("CleanTemp(0) should remove every partial upload")
	}
	if _, err := b.Stat(BlobSnapshot, "snap_keep"); err != nil {
		t.Fatal("a complete blob was removed")
	}
}

type onRead struct {
	r  io.Reader
	fn func()
}

func (o onRead) Read(p []byte) (int, error) { o.fn(); return o.r.Read(p) }

// TestUploadsNeverFillTheDisk: many uploads at once onto a small disk that
// something else also fills. Free space never goes below what is kept free.
func TestUploadsNeverFillTheDisk(t *testing.T) {
	defer func(f func(string) (uint64, error)) { free = f }(free)
	b := &Blobs{Dir: t.TempDir()}
	const size = 40 << 20
	var other atomic.Int64 // eaten by something else
	total := int64(blobReserveBytes + 5*size)
	left := func() int64 {
		used := other.Load()
		filepath.WalkDir(b.Dir, func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if fi, err := d.Info(); err == nil {
					used += fi.Size()
				}
			}
			return nil
		})
		return total - used
	}
	free = func(string) (uint64, error) { return uint64(max(left(), 0)), nil }
	var stored, refused atomic.Int32
	put := func(id string, during func()) {
		room, err := b.Reserve(BlobSnapshot, size)
		if err == nil {
			defer room.Close()
			_, err = b.Put(BlobSnapshot, id, onRead{io.LimitReader(zeros{}, size), during}, "", room)
		}
		switch {
		case err == nil:
			stored.Add(1)
		case errors.Is(err, ErrBlobStoreFull):
			refused.Add(1)
		default:
			t.Error(err)
		}
	}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() { put(fmt.Sprint("s", i), func() {}) })
	}
	wg.Wait()
	if stored.Load() != 5 || refused.Load() != 15 {
		t.Fatalf("stored %d, refused %d; 5 fit", stored.Load(), refused.Load())
	}
	if l := left(); l < blobReserveBytes-1<<20 {
		t.Fatalf("only %d bytes left free", l)
	}
	if b.reserved != 0 {
		t.Fatalf("%d bytes still reserved", b.reserved)
	}
	// Something else fills the disk during an upload: it ends early.
	for i := range 2 {
		b.Delete(BlobSnapshot, fmt.Sprint("s", i))
	}
	for _, bi := range mustList(t, b) {
		b.Delete(BlobSnapshot, bi.ID)
	}
	refused.Store(0)
	other.Store(3*size + size/2) // the upload fits, until the other one eats as fast as it writes
	put("late", func() { other.Add(32 << 10) })
	if refused.Load() != 1 || left() < blobReserveBytes-(32<<20) {
		t.Fatalf("refused %d, %d MiB below what is kept free", refused.Load(), (blobReserveBytes-left())>>20)
	}
	if ents, _ := os.ReadDir(filepath.Join(b.Dir, BlobSnapshot)); len(ents) != 0 {
		t.Fatalf("left behind: %v", ents)
	}
	// Longer than announced.
	room, _ := (&Blobs{Dir: t.TempDir()}).Reserve(BlobSnapshot, 10)
	if room != nil {
		if _, err := b.Put(BlobSnapshot, "long", io.LimitReader(zeros{}, 11), "", room); err == nil {
			t.Fatal("an upload longer than announced was stored")
		}
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func mustList(t *testing.T, b *Blobs) []BlobInfo {
	t.Helper()
	l, err := b.List(BlobSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// TestReservationsKeepTheirPromise: uploads on a small disk whose links break
// at any point. Free space stays above what is kept free, an upload that got
// its room is never refused later, and nothing stays reserved.
func TestReservationsKeepTheirPromise(t *testing.T) {
	defer func(f func(string) (uint64, error)) { free = f }(free)
	const usable = 40 << 20
	var used atomic.Int64
	free = func(string) (uint64, error) { return uint64(blobReserveBytes + usable - used.Load()), nil }
	b := &Blobs{Dir: t.TempDir()}
	var stored, refused atomic.Int32
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Go(func() {
			r := rand.New(rand.NewSource(int64(w)))
			for range 40 {
				size := r.Int63n(12 << 20)
				room, err := b.Reserve(BlobSnapshot, size)
				if err != nil {
					refused.Add(1)
					time.Sleep(time.Millisecond)
					continue
				}
				if r.Intn(2) == 0 {
					size = r.Int63n(size + 1) // the link breaks
				}
				var mine int64
				for mine < size {
					n := min(32<<10, size-mine)
					if _, err := room.Write(make([]byte, n)); err != nil {
						t.Errorf("refused although it had its room: %v", err)
						break
					}
					mine += n
					if u := used.Add(n); u > usable {
						t.Errorf("%d KiB too much on the disk", (u-usable)>>10)
					}
				}
				stored.Add(1)
				room.Close()
				used.Add(-mine)
			}
		})
	}
	wg.Wait()
	if b.reserved != 0 || stored.Load() == 0 || refused.Load() == 0 {
		t.Fatalf("still reserved %d; %d had room, %d not", b.reserved, stored.Load(), refused.Load())
	}
}
