package main

import (
	"os"
	"syscall"
	"testing"
)

func TestDownloadAllocationCreditsOnlyAllocatedBytes(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const size = 4 << 20
	file, err := root.Create("movie.part")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if got := allocatedDownloadFile(root, "movie", size); got != 0 {
		t.Fatalf("sparse file credited %d bytes", got)
	}
	if err := syscall.Fallocate(int(file.Fd()), 0, 0, size/2); err != nil {
		t.Skipf("workspace filesystem does not support fallocate: %v", err)
	}
	if got := allocatedDownloadFile(root, "movie", size); got != size/2 {
		t.Fatalf("credited %d bytes, want %d", got, size/2)
	}
	a := &app{downloadDir: "/downloads", archiveSpace: 20, siteVideoSpace: 10}
	remaining := uint64(100)
	tasks := []downloadTask{{Hash: "existing", Directory: a.downloadDir, Status: 4,
		Metadata: 1, Remaining: &remaining, Allocated: 50}}
	if got := a.assignableDiskSpace(diskSpace{Available: 200, Total: 1000}, tasks, ""); got != 110 {
		t.Fatalf("assignable = %d, want 110", got)
	}
}
