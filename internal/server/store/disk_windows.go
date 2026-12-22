package store

import (
	"errors"

	"golang.org/x/sys/windows"
)

func isDiskFull(err error) bool { return errors.Is(err, windows.ERROR_DISK_FULL) }

func diskSpace(dir string) (free, total uint64, err error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0, err
	}
	err = windows.GetDiskFreeSpaceEx(p, &free, &total, nil)
	return free, total, err
}
