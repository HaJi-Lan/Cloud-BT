package main

import (
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const supportsAllocationCheck = true

// FIEMAP reports allocated logical ranges, including space reserved by fallocate.
// Ignore shared, delayed, compressed, and otherwise ambiguous extents.
func allocatedDownloadFile(root *os.Root, name string, length uint64) uint64 {
	info, err := root.Lstat(name)
	if os.IsNotExist(err) {
		name += ".part"
		info, err = root.Lstat(name)
	}
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return 0
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return 0
	}
	rootInfo, err := root.Stat(".")
	if err != nil || rootInfo.Sys().(*syscall.Stat_t).Dev != opened.Sys().(*syscall.Stat_t).Dev {
		return 0
	}
	type extent struct {
		Logical, Physical, Length uint64
		Reserved64                [2]uint64
		Flags                     uint32
		Reserved                  [3]uint32
	}
	var mapping struct {
		Start, Length                  uint64
		Flags, Mapped, Count, Reserved uint32
		Extents                        [32]extent
	}
	const fiemap = 0xc020660b
	const lastExtent, unwrittenExtent = 1, 0x800
	var allocated uint64
	for range 8 {
		mapping.Length = length - mapping.Start
		mapping.Count = uint32(len(mapping.Extents))
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), fiemap, uintptr(unsafe.Pointer(&mapping)))
		runtime.KeepAlive(file)
		if errno != 0 || mapping.Mapped == 0 || mapping.Mapped > mapping.Count {
			break
		}
		for _, e := range mapping.Extents[:mapping.Mapped] {
			if e.Logical >= length {
				return allocated
			}
			start, end := max(e.Logical, mapping.Start), e.Logical+min(e.Length, length-e.Logical)
			if end > start && e.Flags & ^uint32(lastExtent|unwrittenExtent) == 0 {
				allocated += end - start
			}
			mapping.Start = max(mapping.Start, end)
			if e.Flags&lastExtent != 0 || mapping.Start == length {
				return allocated
			}
		}
	}
	return allocated
}

func downloadDiskSpace(dir string) (diskSpace, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return diskSpace{}, err
	}
	return diskSpace{
		Available: stat.Bavail * uint64(stat.Frsize),
		Total:     stat.Blocks * uint64(stat.Frsize),
	}, nil
}
