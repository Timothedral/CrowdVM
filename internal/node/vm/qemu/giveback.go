package qemu

import (
	"encoding/binary"
	"errors"
	"os"
	"slices"
)

// QEMU on Windows cannot give space back to the drive: what a guest frees is
// used again inside the qcow2 file, but the file never gets smaller (its
// block/file-win32.c knows no discard). So the node does it, once for each
// layer, when the layer is finished: nothing writes to the file any more, and
// QEMU, which may still read from it, never reads a cluster without a reference.

// punchHoles gives parts of f back to the drive; they read as zeros then. nil
// where QEMU does it itself.
var punchHoles func(f *os.File, holes []extent) error

const minHole = 1 << 20 // smaller holes stay: many calls, little space

type extent struct{ off, len int64 }

// giveBack makes holes of the parts of the finished disk file path that hold
// nothing. It must run before the layer is recorded: a recorded layer may be
// uploading, and the checksum of an upload covers every byte of the file.
func giveBack(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	holes, err := qcow2Free(f)
	if err != nil || len(holes) == 0 {
		return err
	}
	return punchHoles(f, holes)
}

// qcow2Free lists the parts of a qcow2 file without a reference (refcount 0),
// from minHole on.
func qcow2Free(f *os.File) (free []extent, err error) {
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	h := make([]byte, 104)
	if _, err := f.ReadAt(h, 0); err != nil {
		return nil, err
	}
	be := binary.BigEndian
	version, bits := be.Uint32(h[4:]), be.Uint32(h[20:])
	if string(h[:4]) != "QFI\xfb" || version < 2 || bits < 9 || bits > 21 {
		return nil, errors.New("not a qcow2 file")
	}
	// Dirty or corrupt: the refcounts may be wrong. Others: unknown layout,
	// except zstd compression (8) and extended L2 entries (16).
	if version > 2 && (be.Uint64(h[72:])&^24 != 0 || be.Uint32(h[96:]) != 4) {
		return nil, errors.New("qcow2 file with features not handled here")
	}
	add := func(off, n int64) {
		n = min(n, st.Size()-off) // the counts go on behind the end of the file
		if last := len(free) - 1; last >= 0 && free[last].off+free[last].len == off {
			free[last].len += max(n, 0)
		} else if n > 0 {
			free = append(free, extent{off, n})
		}
	}
	cs := int64(1) << bits
	table, block := make([]byte, int64(be.Uint32(h[56:]))*cs), make([]byte, cs)
	if _, err := f.ReadAt(table, int64(be.Uint64(h[48:]))); err != nil {
		return nil, err
	}
	span := cs / 2 * cs // what one block of 16-bit refcounts covers
	for i := int64(0); i*8 < int64(len(table)) && i*span < st.Size(); i++ {
		at := int64(be.Uint64(table[i*8:]))
		if at == 0 { // no block: all of them are 0
			add(i*span, span)
			continue
		}
		if _, err := f.ReadAt(block, at); err != nil {
			return nil, err
		}
		for c := int64(0); c < cs/2; c++ {
			if block[c*2] == 0 && block[c*2+1] == 0 {
				add(i*span+c*cs, cs)
			}
		}
	}
	return slices.DeleteFunc(free, func(e extent) bool { return e.len < minHole }), nil
}
