package main

import (
	"os"
	"syscall"
	"unsafe"
)

const supportsAllocationCheck = false

func allocatedDownloadFile(*os.Root, string, uint64) uint64 { return 0 }

var getDiskFreeSpace = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW")

func downloadDiskSpace(dir string) (diskSpace, error) {
	name, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return diskSpace{}, err
	}
	var space diskSpace
	ok, _, err := getDiskFreeSpace.Call(uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(&space.Available)), uintptr(unsafe.Pointer(&space.Total)), 0)
	if ok == 0 {
		return diskSpace{}, err
	}
	return space, nil
}
