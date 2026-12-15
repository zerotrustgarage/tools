package store

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"
)

// MaxList bounds one directory listing so a crowded served folder cannot exhaust memory.
const MaxList = 10000

// Entry describes a file or folder a remote client may see. Links, devices and names the name
// policy refuses are never listed.
type Entry struct {
	Name    string
	Dir     bool
	Size    int64
	ModTime time.Time
}

// Stat describes one served path; "" is the root. With an approved-image manifest, only approved
// files and the folders that contain them exist for remote clients.
func (s *Store) Stat(name string) (Entry, error) {
	n := "."
	if name != "" {
		var e error
		if n, e = Name(name); e != nil {
			return Entry{}, e
		}
		if n, e = s.fold(n); e != nil {
			return Entry{}, e
		}
	}
	info, e := s.root.Lstat(n)
	if e != nil {
		return Entry{}, e
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return Entry{}, os.ErrNotExist
	}
	if s.approved != nil && !s.visible(n, info.IsDir()) {
		return Entry{}, os.ErrNotExist
	}
	return Entry{Name: info.Name(), Dir: info.IsDir(), Size: info.Size(), ModTime: info.ModTime()}, nil
}

// List returns the entries of a served folder, sorted by name, at most MaxList of them.
func (s *Store) List(dir string) ([]Entry, error) {
	n := "."
	if dir != "" {
		var e error
		if n, e = Name(dir); e != nil {
			return nil, e
		}
		if n, e = s.fold(n); e != nil {
			return nil, e
		}
	}
	if info, e := s.root.Lstat(n); e != nil {
		return nil, e
	} else if !info.IsDir() || s.approved != nil && !s.visible(n, true) {
		return nil, errors.New("not a folder")
	}
	f, e := s.root.OpenFile(n, os.O_RDONLY|nonblock, 0)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	out := []Entry{}
	for len(out) < MaxList {
		batch, err := f.ReadDir(256)
		for _, d := range batch {
			if len(out) >= MaxList {
				break
			}
			if d.Type()&^fs.ModeDir != 0 {
				continue
			}
			if _, e := Name(d.Name()); e != nil || strings.Contains(d.Name(), "/") {
				continue
			}
			full := d.Name()
			if n != "." {
				full = n + "/" + d.Name()
			}
			if s.approved != nil && !s.visible(full, d.IsDir()) {
				continue
			}
			info, e := d.Info()
			if e != nil {
				continue
			}
			out = append(out, Entry{Name: d.Name(), Dir: d.IsDir(), Size: info.Size(), ModTime: info.ModTime()})
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// visible reports whether an approved-mode client may see a path: an approved file, or a folder
// on the way to one. Names compare exactly as the manifest spells them.
func (s *Store) visible(n string, dir bool) bool {
	if !dir {
		_, ok := s.approved[n]
		return ok
	}
	if n == "." {
		return len(s.approved) > 0
	}
	for name := range s.approved {
		if strings.HasPrefix(name, n+"/") {
			return true
		}
	}
	return false
}
