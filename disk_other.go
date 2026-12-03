//go:build !linux && !windows

package main

import "errors"

func downloadDiskSpace(string) (diskSpace, error) {
	return diskSpace{}, errors.New("download disk space is unavailable on this platform")
}
