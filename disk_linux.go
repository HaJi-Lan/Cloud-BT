package main

import "syscall"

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
