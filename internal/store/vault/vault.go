// Package vault is the bbolt-backed store for sealed secrets, harness env values, JSON overlays, caches and
// settings backups. Secret values are never logged, printed or placed in error text.
package vault

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

const (
	dirPerm        = 0o700
	filePerm       = 0o600
	defaultTimeout = 2 * time.Second
)

// Options locates a vault file; a nil KeyProvider means DefaultKeyProvider("") and a zero Timeout means 2s.
type Options struct {
	Path        string
	KeyProvider KeyProvider
	Timeout     time.Duration
}

// Store is one open vault. The root key is resolved on first secret access and cached until Close.
type Store struct {
	db       *bolt.DB
	path     string
	provider KeyProvider

	mu     sync.Mutex // guards meta, key and source, and serializes secret sealing against RotateKey
	meta   Meta
	key    []byte
	source KeySource
}

func (o Options) normalized() (Options, error) {
	if o.Path == "" {
		return o, errors.New("vault: empty path")
	}
	if o.KeyProvider == nil {
		o.KeyProvider = DefaultKeyProvider("")
	}
	if o.Timeout <= 0 {
		o.Timeout = defaultTimeout
	}
	return o, nil
}

func openDB(path string, timeout time.Duration, readOnly bool) (*bolt.DB, error) {
	db, err := bolt.Open(path, filePerm, &bolt.Options{Timeout: timeout, ReadOnly: readOnly})
	if err != nil {
		return nil, fmt.Errorf("vault: open %s: %w", path, err)
	}
	if readOnly {
		return db, nil
	}
	if info, statErr := os.Stat(path); statErr != nil || info.Mode().Perm() != filePerm {
		if err := os.Chmod(path, filePerm); err != nil {
			return nil, errors.Join(fmt.Errorf("vault: chmod %s: %w", path, err), db.Close())
		}
	}
	return db, nil
}

// Init returns a key only with KeyGenerated: minted, unstored, and lost on Close unless the caller shows it once.
func Init(ctx context.Context, opts Options) (*Store, []byte, KeySource, error) {
	opts, err := opts.normalized()
	if err != nil {
		return nil, nil, "", err
	}
	if err := os.MkdirAll(filepath.Dir(opts.Path), dirPerm); err != nil {
		return nil, nil, "", fmt.Errorf("vault: create parent of %s: %w", opts.Path, err)
	}
	db, err := openDB(opts.Path, opts.Timeout, false)
	if err != nil {
		return nil, nil, "", err
	}
	meta, err := ensureLayout(db)
	if err != nil {
		return nil, nil, "", errors.Join(err, db.Close())
	}
	s := &Store{db: db, path: opts.Path, provider: opts.KeyProvider, meta: meta}
	minted, source, err := s.bootstrapKey(ctx)
	if err != nil {
		return nil, nil, "", errors.Join(err, db.Close())
	}
	return s, minted, source, nil
}

// ensureLayout creates missing buckets and, for a new file, a fresh vault_id with kid k1, in one transaction.
func ensureLayout(db *bolt.DB) (Meta, error) {
	var meta Meta
	err := db.Update(func(tx *bolt.Tx) error {
		if err := createBuckets(tx); err != nil {
			return err
		}
		existing, err := readMeta(tx)
		if err == nil {
			meta = existing
			return nil
		}
		if !errors.Is(err, ErrNotInitialized) {
			return err
		}
		if meta, err = newMeta(); err != nil {
			return err
		}
		return writeMeta(tx, meta)
	})
	return meta, err
}

// bootstrapKey mints a key only when no source has one and no secret is sealed under a key that may exist elsewhere.
func (s *Store) bootstrapKey(ctx context.Context) ([]byte, KeySource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key, source, err := s.provider.Get(ctx, s.meta.VaultID, s.meta.KID)
	if err == nil {
		if len(key) != RootKeySize {
			return nil, "", fmt.Errorf("vault: root key from %s is %d bytes, want %d", source, len(key), RootKeySize)
		}
		s.key, s.source = bytes.Clone(key), source
		return nil, source, nil
	}
	if !errors.Is(err, ErrKeyNotFound) && !errors.Is(err, ErrKeyringUnavailable) {
		return nil, "", err
	}
	sealed, err := s.countSecrets()
	if err != nil {
		return nil, "", err
	}
	if sealed > 0 {
		return nil, "", fmt.Errorf("vault %s holds %d sealed secrets but no root key: %w",
			s.meta.VaultID, sealed, ErrKeyNotFound)
	}
	if key, err = newRootKey(); err != nil {
		return nil, "", err
	}
	if err := s.provider.Put(ctx, s.meta.VaultID, s.meta.KID, key); err != nil {
		if !errors.Is(err, ErrKeyringUnavailable) {
			return nil, "", err
		}
		s.key, s.source = bytes.Clone(key), KeyGenerated
		return key, KeyGenerated, nil
	}
	s.key, s.source = bytes.Clone(key), KeyKeyring
	return nil, KeyKeyring, nil
}

// Open opens an existing vault read-write; it never creates the file.
func Open(ctx context.Context, opts Options) (*Store, error) {
	return open(ctx, opts, false)
}

// OpenReadOnly takes the shared file lock and changes nothing, so a report can read names and counts.
func OpenReadOnly(ctx context.Context, opts Options) (*Store, error) {
	return open(ctx, opts, true)
}

func open(ctx context.Context, opts Options, readOnly bool) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts, err := opts.normalized()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(opts.Path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s: %w", opts.Path, ErrNotInitialized)
		}
		return nil, fmt.Errorf("vault: stat %s: %w", opts.Path, err)
	}
	db, err := openDB(opts.Path, opts.Timeout, readOnly)
	if err != nil {
		return nil, err
	}
	meta, err := loadMeta(db)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &Store{db: db, path: opts.Path, provider: opts.KeyProvider, meta: meta}, nil
}

// loadMeta reads meta and checks every bucket exists, so later calls never meet a half-built file.
func loadMeta(db *bolt.DB) (Meta, error) {
	var meta Meta
	err := db.View(func(tx *bolt.Tx) error {
		var err error
		if meta, err = readMeta(tx); err != nil {
			return err
		}
		for _, name := range allBuckets {
			if _, err := bucketOf(tx, name); err != nil {
				return err
			}
		}
		return nil
	})
	return meta, err
}

// Close releases the file lock and wipes the cached root key.
func (s *Store) Close() error {
	s.mu.Lock()
	clear(s.key)
	s.key, s.source = nil, ""
	s.mu.Unlock()
	return s.db.Close()
}

func (s *Store) Meta() Meta {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta
}

func (s *Store) Path() string {
	return s.path
}

// rootKeyLocked returns the cached root key, resolving it through the provider once; s.mu must be held.
func (s *Store) rootKeyLocked(ctx context.Context) ([]byte, KeySource, error) {
	if s.key != nil {
		return s.key, s.source, nil
	}
	key, source, err := s.provider.Get(ctx, s.meta.VaultID, s.meta.KID)
	if err != nil {
		return nil, "", fmt.Errorf("vault %s: root key (set %s, the OS keyring item %s/%s, or a key command): %w",
			s.meta.VaultID, EnvKeyVar, KeyringService, KeyringAccount(s.meta.VaultID, s.meta.KID), err)
	}
	if len(key) != RootKeySize {
		return nil, "", fmt.Errorf("vault: root key from %s is %d bytes, want %d", source, len(key), RootKeySize)
	}
	s.key, s.source = bytes.Clone(key), source
	return key, source, nil
}

func (s *Store) countSecrets() (int, error) {
	names, err := s.keys(bucketSecrets)
	return len(names), err
}

// SetSecret seals value under the current kid; the value never appears in errors.
func (s *Store) SetSecret(ctx context.Context, name, value string) error {
	if err := checkName("secret", name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key, _, err := s.rootKeyLocked(ctx)
	if err != nil {
		return err
	}
	sealed, err := seal(key, s.meta.sealContext(), name, []byte(value))
	if err != nil {
		return err
	}
	return s.put(bucketSecrets, name, sealed)
}

// GetSecret returns the plaintext of name, or an error wrapping ErrNotFound.
func (s *Store) GetSecret(ctx context.Context, name string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok, err := s.get(bucketSecrets, name)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("secret %q: %w", name, ErrNotFound)
	}
	key, _, err := s.rootKeyLocked(ctx)
	if err != nil {
		return "", err
	}
	plaintext, err := openSealed(key, s.meta.sealContext(), name, raw)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

func (s *Store) DeleteSecret(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.remove(bucketSecrets, name)
}

// ListSecrets returns secret names only, sorted; values stay sealed.
func (s *Store) ListSecrets() ([]string, error) {
	return s.keys(bucketSecrets)
}
