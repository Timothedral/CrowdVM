package store

import (
	"errors"

	"golang.org/x/sys/windows"
)

func isDiskFull(err error) bool { return errors.Is(err, windows.ERROR_DISK_FULL) }

func diskFree(dir string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free uint64
	err = windows.GetDiskFreeSpaceEx(p, &free, nil, nil)
	return free, err
}
