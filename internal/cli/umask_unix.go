//go:build !windows

package cli

import (
	"os"
	"syscall"
)

// umask is what the user's new files must not allow.
func umask() os.FileMode {
	m := syscall.Umask(0o077)
	syscall.Umask(m)
	return os.FileMode(m)
}
