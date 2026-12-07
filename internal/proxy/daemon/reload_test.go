package daemon

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/proxy/team"
)

func TestTeamReloaderReloadsOnMtimeAdvance(t *testing.T) {
	watch := filepath.Join(t.TempDir(), "vault-v1.db")
	if err := os.WriteFile(watch, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	t1, _ := team.Load(nil, nil)
	t2, _ := team.Load(nil, nil)
	var loads atomic.Int32
	r := newTeamReloader(t1, watch, time.Millisecond, func() (*team.Teams, error) {
		loads.Add(1)
		return t2, nil
	}, nil)

	if got := r.Get(); got != t1 || loads.Load() != 0 {
		t.Fatalf("before change: got=%p loads=%d, want initial with 0 loads", got, loads.Load())
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(watch, future, future); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Millisecond)
	if got := r.Get(); got != t2 || loads.Load() != 1 {
		t.Fatalf("after mtime advance: got=%p loads=%d, want reloaded with 1 load", got, loads.Load())
	}
	time.Sleep(3 * time.Millisecond)
	if got := r.Get(); got != t2 || loads.Load() != 1 {
		t.Fatalf("unchanged second check: loads=%d, want still 1", loads.Load())
	}
}
