package store

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestListAndStat(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "fw", "deep"), 0700)
	os.WriteFile(filepath.Join(root, "fw", "image.bin"), []byte("12345"), 0600)
	os.WriteFile(filepath.Join(root, "fw", "deep", "other.bin"), []byte("x"), 0600)
	os.WriteFile(filepath.Join(root, "top.cfg"), []byte("x"), 0600)
	os.MkdirAll(filepath.Join(root, ".ztg-promote-123"), 0700)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0600)
	if runtime.GOOS != "windows" {
		if e := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "link")); e != nil {
			t.Fatal(e)
		}
	}
	s, e := Open(root, false)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	list, e := s.List("")
	if e != nil {
		t.Fatal(e)
	}
	names := []string{}
	for _, v := range list {
		names = append(names, v.Name)
	}
	if len(names) != 2 || names[0] != "fw" || names[1] != "top.cfg" || !list[0].Dir {
		t.Fatalf("root listing %v (links and promotion stages must be hidden)", names)
	}
	if v, e := s.Stat("fw/image.bin"); e != nil || v.Size != 5 || v.Dir {
		t.Fatal(v, e)
	}
	for _, bad := range []string{"../x", "fw/../../x", "link", "CON"} {
		if _, e := s.Stat(bad); e == nil {
			t.Errorf("Stat(%q) succeeded", bad)
		}
		if _, e := s.List(bad); e == nil {
			t.Errorf("List(%q) succeeded", bad)
		}
	}
	if _, e := s.List("top.cfg"); e == nil {
		t.Fatal("listed a file as a folder")
	}

	// Approved mode shows only approved files and the folders that lead to them.
	if e = s.Approve(map[string]string{"fw/image.bin": "00"}); e != nil {
		t.Fatal(e)
	}
	if list, e = s.List(""); e != nil || len(list) != 1 || list[0].Name != "fw" {
		t.Fatal(list, e)
	}
	if list, e = s.List("fw"); e != nil || len(list) != 1 || list[0].Name != "image.bin" {
		t.Fatal(list, e)
	}
	for _, hidden := range []string{"top.cfg", "fw/deep", "fw/deep/other.bin"} {
		if _, e := s.Stat(hidden); e == nil {
			t.Errorf("approved mode exposed %s", hidden)
		}
	}
}

func TestListFoldCase(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "Images"), 0700)
	os.WriteFile(filepath.Join(root, "Images", "A.bin"), []byte("x"), 0600)
	s, e := Open(root, true)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if list, e := s.List("images"); e != nil || len(list) != 1 || list[0].Name != "A.bin" {
		t.Fatal(list, e)
	}
	if v, e := s.Stat("IMAGES/a.BIN"); e != nil || v.Name != "A.bin" {
		t.Fatal(v, e)
	}
}
