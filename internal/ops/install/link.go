package install

import (
	"os"
	"path/filepath"
)

// link creates the symlink at a temp name and renames it over the path, so readers never see a gap.
func link(s *Step) error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return err
	}
	tmp := s.Path + ".linktmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(s.Target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.Path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
