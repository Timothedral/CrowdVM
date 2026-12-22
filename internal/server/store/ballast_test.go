package store

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// CROWDVM_SMALL_DIR is a small empty file system (test/e2e/drivefull.sh mounts
// a tmpfs of 2 GiB): something else fills it to the last byte.
func TestDatabaseWritesOnAFullDrive(t *testing.T) {
	dir := os.Getenv("CROWDVM_SMALL_DIR")
	if dir == "" {
		t.Skip("needs CROWDVM_SMALL_DIR")
	}
	for _, reserve := range []bool{false, true} {
		d, err := Open(filepath.Join(dir, "x.db"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS t(v TEXT)`); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		if reserve {
			go d.KeepRoom(ctx, func(m string, a ...any) { t.Log(m, a) })
			for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				if fi, err := os.Stat(d.ballast()); err == nil && fi.Size() == ballastBytes {
					break
				} else if time.Now().After(end) {
					t.Fatal("no reserve was made")
				}
			}
		}
		f, err := os.Create(filepath.Join(dir, "foreign"))
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(f, zeros{})
		f.Close()
		t.Logf("something else wrote %d MiB until: %v", n>>20, err)
		failed := 0
		for range 2000 { // 8 MB
			if _, err := d.Exec(`INSERT INTO t VALUES(hex(randomblob(2000)))`); err != nil {
				failed++
			}
		}
		t.Logf("reserve %v: %d of 2000 writes failed", reserve, failed)
		if reserve != (failed == 0) {
			t.Errorf("reserve %v: %d of 2000 writes failed", reserve, failed)
		}
		cancel()
		d.Close()
		for _, p := range []string{"x.db", "x.db-wal", "x.db-shm", "foreign", ballastName} {
			os.Remove(filepath.Join(dir, p))
		}
	}
}

// Any write that finds no room gives the reserve back (here: sqlite's own page
// limit, which reports the same error).
func TestFullDatabaseGetsItsReserve(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.SetMaxOpenConns(1)
	if _, err := d.Exec(`CREATE TABLE t(v BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`PRAGMA max_page_count=20`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.ballast(), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO t VALUES(zeroblob(1000000))`); err == nil || !isFull(err) {
		t.Fatalf("want a full database, got %v", err)
	}
	if _, err := os.Stat(d.ballast()); !os.IsNotExist(err) {
		t.Fatal("the reserve was not given up")
	}
}

// The database gets its own reserve also on a drive where only stops and saves
// are still stored.
func TestReserveIsMadeBelowTheUploadReserve(t *testing.T) {
	defer func(f func(string) (uint64, uint64, error)) { DiskSpace = f }(DiskSpace)
	DiskSpace = func(string) (uint64, uint64, error) { return 2 << 30, 200 << 30, nil }
	d, err := Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d.KeepRoom(ctx, func(m string, a ...any) { t.Log(m, a) })
	if fi, err := os.Stat(d.ballast()); err != nil || fi.Size() != ballastBytes {
		t.Fatalf("no reserve was made: %v", err)
	}
}
