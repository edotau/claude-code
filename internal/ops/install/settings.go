package install

import (
	"errors"
	"os"
	"path/filepath"
)

// seedSettings creates settings.json only when absent; O_EXCL keeps an owner file safe against a race.
func seedSettings(o Options, s *Step) error {
	data := o.SeedContent
	if len(data) == 0 {
		data = []byte("{}\n")
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(s.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		s.Status, s.Reason = Keep, "settings.json exists; owner-edited, never rewritten"
		return nil
	}
	if err != nil {
		return err
	}
	n, err := f.Write(data)
	s.Bytes = int64(n)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
