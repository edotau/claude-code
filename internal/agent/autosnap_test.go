package agent

import (
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// dirSnap is an in-memory copy of a config dir (modes and mtimes kept), restored into each test's own dir.
type dirSnap struct {
	entries []snapEntry
	extra   [][]string // fixture values built alongside the dir
}

type snapEntry struct {
	rel  string
	mode fs.FileMode
	data []byte
	mod  fs.FileInfo
}

var autoSnap struct {
	sync.Mutex
	snap *dirSnap
}

func takeDirSnap(t testing.TB, dir string) *dirSnap {
	t.Helper()
	s := &dirSnap{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		e := snapEntry{rel: p[len(dir)+1:], mode: info.Mode(), mod: info}
		if info.Mode().IsRegular() {
			if e.data, err = os.ReadFile(p); err != nil {
				return err
			}
		} else if !d.IsDir() {
			return nil
		}
		s.entries = append(s.entries, e)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *dirSnap) restore(t testing.TB, dir string) {
	t.Helper()
	for _, e := range s.entries { // WalkDir order: a dir precedes its children
		p := filepath.Join(dir, e.rel)
		if e.mode.IsDir() {
			if err := os.MkdirAll(p, e.mode.Perm()); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(p, e.data, e.mode.Perm()); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, e.mod.ModTime(), e.mod.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
}
