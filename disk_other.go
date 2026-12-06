//go:build !linux && !windows

package main

import (
	"errors"
	"os"
)

const supportsAllocationCheck = false

func allocatedDownloadFile(*os.Root, string, uint64) uint64 { return 0 }

func downloadDiskSpace(string) (diskSpace, error) {
	return diskSpace{}, errors.New("download disk space is unavailable on this platform")
}
