package slots

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestAcquireReleaseAndCapacity(t *testing.T) {
	dir := t.TempDir()
	m, err := NewManager(dir, 2)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	login := route.ProviderDatabricks.Login("acct")
	s1, err := m.Acquire(Slot{Login: login})
	if err != nil {
		t.Fatalf("Acquire(1) error = %v", err)
	}
	s2, err := m.Acquire(Slot{Login: login})
	if err != nil {
		t.Fatalf("Acquire(2) error = %v", err)
	}
	if s1.ID == "" || s2.ID == "" || s1.ID == s2.ID || s1.PID != os.Getpid() || m.InFlight(login) != 2 {
		t.Fatalf("slots = %+v, %+v, inFlight = %d; want 2 distinct live slots", s1, s2, m.InFlight(login))
	}
	if _, err := m.Acquire(Slot{Login: login}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("Acquire(over cap) error = %v; want ErrCapacity", err)
	}
	if err := m.Release(s1.ID); err != nil {
		t.Fatalf("Release(s1) error = %v", err)
	}
	if err := m.Release(s1.ID); err != nil || m.InFlight(login) != 1 {
		t.Fatalf("idempotent Release(s1) = %v, inFlight = %d; want nil, 1", err, m.InFlight(login))
	}
	reloaded, err := NewManager(dir, 2)
	if err != nil || reloaded.InFlight(login) != 1 {
		t.Fatalf("reloaded NewManager() = %d, %v; want 1, nil", reloaded.InFlight(login), err)
	}
	if err := m.Release(""); err == nil {
		t.Fatal("Release(empty) = nil; want error")
	}
	if _, err := m.Acquire(Slot{Login: "invalid"}); err == nil {
		t.Fatal("Acquire(invalid login) = nil; want error")
	}
}

func TestPickLeastLoaded(t *testing.T) {
	a := route.ProviderDatabricks.Login("a")
	b := route.ProviderDatabricks.Login("b")
	c := route.ProviderDatabricks.Login("c")
	snap := Snapshot{
		Cap:   2,
		Slots: []Slot{{ID: "1", Login: a}, {ID: "2", Login: a}, {ID: "3", Login: b}},
		Last:  map[route.LoginID]uint64{a: 3, b: 2, c: 1},
	}
	if got := snap.PickLeastLoaded([]route.LoginID{"invalid", a, b, c}); got != c {
		t.Fatalf("PickLeastLoaded(all) = %q; want %q", got, c)
	}
	if got := snap.PickLeastLoaded([]route.LoginID{a, b}); got != b {
		t.Fatalf("PickLeastLoaded(a,b) = %q; want %q", got, b)
	}
	if got := snap.PickLeastLoaded([]route.LoginID{a}); got != "" {
		t.Fatalf("PickLeastLoaded(full) = %q; want empty", got)
	}
	tied := Snapshot{Cap: 2, Last: map[route.LoginID]uint64{a: 5, b: 2}}
	if got := tied.PickLeastLoaded([]route.LoginID{a, b}); got != b {
		t.Fatalf("PickLeastLoaded(tie) = %q; want oldest %q", got, b)
	}
}

func TestInvalidDiskStateRejected(t *testing.T) {
	bad := []string{
		`{bad`,
		`{"schema":99,"slots":[],"last":{}}`,
		`{"schema":1,"slots":[],"last":{"openai·acct":5},"sequence":1}`,
	}
	for i, body := range bad {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "pool.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewManager(dir, 2); err == nil {
			t.Errorf("case %d: NewManager(%s) = nil; want error", i, body)
		}
	}
}
