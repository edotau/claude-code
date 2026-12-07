package session

import (
	"errors"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
)

func testSigner(t *testing.T) *auth.SessionSigner {
	t.Helper()
	signer, err := auth.NewSessionSigner([]byte("opaque-fixture-router-secret-1234"))
	if err != nil {
		t.Fatalf("NewSessionSigner: %v", err)
	}
	return signer
}

func TestStoreMintValidateRevoke(t *testing.T) {
	if _, err := NewStore(nil, nil); err == nil {
		t.Fatal("NewStore(nil, nil) should fail")
	}
	signer := testSigner(t)
	store, err := NewStore(signer, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	tok, entry, err := store.Mint(auth.SessionClaims{Profiles: []route.ProfileID{"p1"}, Agent: route.AgentClaude})
	if err != nil || entry.Nonce == "" || store.Count() != 1 {
		t.Fatalf("Mint: err=%v entry=%+v count=%d", err, entry, store.Count())
	}
	got, err := store.Validate(tok)
	if err != nil || got.Nonce != entry.Nonce {
		t.Fatalf("Validate minted: got=%+v err=%v", got, err)
	}
	if _, err := store.Validate(tok + "x"); err == nil {
		t.Fatal("Validate should reject tampered token")
	}
	// A valid token signed outside this Store is admitted on first Validate.
	extTok, err := signer.Mint(auth.SessionClaims{Profiles: []route.ProfileID{"p2"}})
	if err != nil {
		t.Fatalf("external Mint: %v", err)
	}
	if _, err := store.Validate(extTok); err != nil || store.Count() != 2 {
		t.Fatalf("Validate external: err=%v count=%d", err, store.Count())
	}
	if !store.Revoke(entry.Nonce) || store.Revoke(entry.Nonce) {
		t.Fatal("Revoke should return true once then false")
	}
	if _, err := store.Validate(tok); !errors.Is(err, ErrRevoked) {
		t.Fatalf("Validate revoked: want ErrRevoked, got %v", err)
	}
}

func TestStoreAliveAndExpirySweep(t *testing.T) {
	signer := testSigner(t)
	now := time.Now().UTC()
	alive, probes := true, 0
	store, err := NewStore(signer, func(int, string) bool {
		probes++
		return alive
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	store.now = func() time.Time { return now }

	tokA, _, err := store.Mint(auth.SessionClaims{
		Profiles: []route.ProfileID{"p1"}, PID: 4242, Start: "s1",
		IssuedAt: now.Unix(), ExpiresAt: now.Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("Mint tokA: %v", err)
	}
	if _, err := store.Validate(tokA); err != nil || probes != 1 {
		t.Fatalf("first Validate: err=%v probes=%d", err, probes)
	}
	if _, err := store.Validate(tokA); err != nil || probes != 1 {
		t.Fatalf("throttled Validate should skip alive probe: err=%v probes=%d", err, probes)
	}
	// Once aliveRecheck passes and the bound process is dead, Validate auto-revokes.
	now = now.Add(aliveRecheck + time.Second)
	alive = false
	if _, err := store.Validate(tokA); !errors.Is(err, ErrRevoked) || probes != 2 || store.Count() != 0 {
		t.Fatalf("dead PID: err=%v probes=%d count=%d", err, probes, store.Count())
	}
	// Expired sessions are dropped by List and Count.
	if _, _, err := store.Mint(auth.SessionClaims{
		Profiles: []route.ProfileID{"p2"}, IssuedAt: now.Unix(), ExpiresAt: now.Add(time.Minute).Unix(),
	}); err != nil {
		t.Fatalf("Mint expiring: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if list := store.List(); len(list) != 0 || store.Count() != 0 {
		t.Fatalf("expired entry not swept: list=%+v", list)
	}
}
