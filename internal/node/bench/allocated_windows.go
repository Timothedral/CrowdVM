package bench

import (
	"io/fs"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procGetCompressedFileSize = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetCompressedFileSizeW")

// Allocated is the space a file takes on the drive. It asks by path: the size
// in a directory listing is old while a program (qemu) has the file open.
func Allocated(path string, fi fs.FileInfo) int64 {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fi.Size()
	}
	var high uint32
	low, _, err := procGetCompressedFileSize.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&high)))
	if uint32(low) == 0xFFFFFFFF && err != windows.ERROR_SUCCESS {
		return fi.Size()
	}
	return int64(high)<<32 | int64(uint32(low))
}
