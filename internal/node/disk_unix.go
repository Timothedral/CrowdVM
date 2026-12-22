//go:build !windows

package node

import (
	"io/fs"
	"syscall"
)

// allocated is the space a file takes on the drive: a trim in a sandbox
// makes holes in its disk file and leaves its length.
func allocated(_ string, fi fs.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Blocks * 512
	}
	return fi.Size()
}
