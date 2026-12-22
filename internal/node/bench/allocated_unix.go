//go:build !windows

package bench

import (
	"io/fs"
	"syscall"
)

// Allocated is the space a file takes on the drive: a trim in a sandbox
// makes holes in its disk file and leaves its length.
func Allocated(_ string, fi fs.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Blocks * 512
	}
	return fi.Size()
}
