package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"time"

	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

// The database must be writable also when something else fills the server's
// drive: a write that is lost there can lose a sandbox's newest disk. So a file
// next to it holds room that is given to it when a write finds none.
const (
	ballastBytes = 256 << 20
	ballastName  = "reserved-for-the-database"
	// lowBytes: below this the room is given back before a write fails.
	lowBytes = 32 << 20
)

func (d *DB) ballast() string { return filepath.Join(filepath.Dir(d.Path), ballastName) }

// KeepRoom holds the reserve until ctx ends: it is made while the drive has
// plenty, given up when the drive is full, and made again later. logf hears of
// both.
func (d *DB) KeepRoom(ctx context.Context, logf func(msg string, args ...any)) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		n, _, err := DiskSpace(filepath.Dir(d.Path))
		_, serr := os.Stat(d.ballast())
		switch {
		case err != nil:
		case serr == nil && n < lowBytes:
			logf("the drive is full: giving the database its reserve", "freeMiB", n>>20)
			d.dropBallast()
		case os.IsNotExist(serr) && n > blobReserveBytes+2*ballastBytes:
			if err := d.makeBallast(); err != nil {
				logf("could not reserve room for the database", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (d *DB) dropBallast() bool { return os.Remove(d.ballast()) == nil }

// makeBallast writes random data: a file system may compress or not store
// zeros.
func (d *DB) makeBallast() error {
	tmp := d.ballast() + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	buf := make([]byte, 1<<20)
	_, _ = rand.Read(buf)
	for n := 0; n < ballastBytes && err == nil; n += len(buf) {
		_, err = f.Write(buf)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, d.ballast())
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// isFull: the database could not be written for lack of room.
func isFull(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && (e.Code()&0xff == lib.SQLITE_FULL || e.Code() == lib.SQLITE_IOERR_WRITE || e.Code() == lib.SQLITE_IOERR_SHMSIZE)
}

// Exec is sql.DB.Exec. A write that finds the drive full gets the reserve and
// is made again; sqlite undid the first one.
func (d *DB) Exec(query string, args ...any) (sql.Result, error) {
	res, err := d.DB.Exec(query, args...)
	if err != nil && isFull(err) && d.dropBallast() {
		return d.DB.Exec(query, args...)
	}
	return res, err
}
