package vault

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	bolt "go.etcd.io/bbolt"
)

// RotateKey stores the new key under the next kid, then re-seals and switches kid in one tx; the old kid's keyring
// item is never touched, so a crash on either side of the commit leaves the key the file needs. An env- or
// command-sourced vault gets the same keyring copy when a keyring exists, and the caller still installs newKey.
func (s *Store) RotateKey(ctx context.Context) (newKID string, rotatedCount int, newKey []byte, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldKey, source, err := s.rootKeyLocked(ctx)
	if err != nil {
		return "", 0, nil, err
	}
	newKID, err = nextKID(s.meta.KID)
	if err != nil {
		return "", 0, nil, err
	}
	if newKey, err = newRootKey(); err != nil {
		return "", 0, nil, err
	}
	next := s.meta
	next.KID = newKID
	if err := s.provider.Put(ctx, next.VaultID, newKID, newKey); err != nil {
		if source == KeyKeyring || !errors.Is(err, ErrKeyringUnavailable) {
			clear(newKey)
			return "", 0, nil, fmt.Errorf("vault: store rotated key: %w", err)
		}
	}
	err = s.db.Update(func(tx *bolt.Tx) error {
		n, err := resealAll(tx, oldKey, s.meta.sealContext(), newKey, next.sealContext())
		if err != nil {
			return err
		}
		rotatedCount = n
		return writeMeta(tx, next)
	})
	if err != nil {
		// The item already stored under newKID is unused: meta still names the old kid, and a retry overwrites it.
		clear(newKey)
		return "", 0, nil, err
	}
	s.commitRotation(next, newKey, source)
	return newKID, rotatedCount, newKey, nil
}

// commitRotation swaps the cached key; s.mu must be held.
func (s *Store) commitRotation(next Meta, newKey []byte, source KeySource) {
	clear(s.key)
	s.meta = next
	s.key = append([]byte(nil), newKey...)
	if source != KeyKeyring {
		source = KeyGenerated
	}
	s.source = source
}

// resealAll decrypts each secret under the old generation and seals it under the new one; any failure aborts the tx.
func resealAll(tx *bolt.Tx, oldKey []byte, oldSC sealContext, newKey []byte, newSC sealContext) (int, error) {
	b, err := bucketOf(tx, bucketSecrets)
	if err != nil {
		return 0, err
	}
	resealed := map[string][]byte{}
	err = b.ForEach(func(k, v []byte) error {
		name := string(k)
		plaintext, err := openSealed(oldKey, oldSC, name, v)
		if err != nil {
			return err
		}
		defer clear(plaintext)
		sealed, err := seal(newKey, newSC, name, plaintext)
		if err != nil {
			return err
		}
		resealed[name] = sealed
		return nil
	})
	if err != nil {
		return 0, err
	}
	// Writes happen after the walk because bbolt forbids mutating a bucket inside ForEach.
	for name, sealed := range resealed {
		if err := b.Put([]byte(name), sealed); err != nil {
			return 0, fmt.Errorf("vault: re-seal %q: %w", name, err)
		}
	}
	return len(resealed), nil
}

// nextKID turns "k<n>" into "k<n+1>".
func nextKID(kid string) (string, error) {
	digits, ok := strings.CutPrefix(kid, "k")
	n, err := strconv.Atoi(digits)
	if !ok || err != nil || n < 1 {
		return "", fmt.Errorf("vault: kid %q is not k<n>", kid)
	}
	return "k" + strconv.Itoa(n+1), nil
}
