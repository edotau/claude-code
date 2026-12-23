//go:build regression

package tree

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadIDsSeesRecordBeingReplacedRegression(t *testing.T) {
	const id = "20260101T000000.0001-claude"
	dir := t.TempDir()
	path := filepath.Join(dir, id+".json")
	write := func(i int) error {
		raw := fmt.Sprintf(`{"id":%q,"status":"running","time":"2026-01-01T00:00:00Z","answer":"%d"}`, id, i)
		if err := os.WriteFile(path+".tmp", []byte(raw), 0o600); err != nil {
			return err
		}
		return os.Rename(path+".tmp", path)
	}
	if err := write(0); err != nil {
		t.Fatal(err)
	}
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for i := 1; ; i++ {
			select {
			case <-stop:
				done <- nil
				return
			case <-time.After(20 * time.Microsecond):
				if err := write(i); err != nil {
					done <- err
					return
				}
			}
		}
	}()
	reader := NewReader(dir)
	for i := range 5000 {
		if got := reader.ReadIDs([]string{id}); len(got.Records) != 1 || got.Records[0].Dispatch == nil {
			t.Errorf("read %d lost a live record: %+v", i, got.Records)
			break
		}
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
