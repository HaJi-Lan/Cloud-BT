package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveMemberPaths(t *testing.T) {
	members, err := parseArchiveMembers("Path = dir\r\nFolder = +\r\n\r\nPath = dir\\文件.txt\r\nSize = 12\r\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 2 || !members[0].directory || members[1].local != filepath.Join("dir", "文件.txt") || members[1].size != 12 {
		t.Fatalf("unexpected members: %+v", members)
	}

	for _, path := range []string{"../file", "dir\\..\\file", "/file", "C:\\file"} {
		if _, err := parseArchiveMembers("Path = " + path + "\nSize = 5\n"); err == nil {
			t.Errorf("accepted unsafe path %q", path)
		}
	}
	link := "Path = link\nSize = 0\nSymbolic Link = file\n"
	if _, err := parseArchiveMembers(link); err == nil || !strings.Contains(err.Error(), "链接") {
		t.Fatalf("expected symbolic link rejection, got %v", err)
	}
}
