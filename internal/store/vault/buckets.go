package vault

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"
)

const (
	bucketMeta            = "meta"
	bucketSecrets         = "secrets"
	bucketEnv             = "env"
	bucketOverlay         = "overlay"
	bucketCache           = "cache"
	bucketSettingsBackups = "settings_backups"

	metaSchema    = "schema"
	metaVaultID   = "vault_id"
	metaKID       = "kid"
	metaCreatedAt = "created_at"

	// SchemaVersion is the only layout this package reads or writes.
	SchemaVersion = "1"
	// FirstKID names the key generation of a fresh vault; RotateKey increments it.
	FirstKID = "k1"
	// MaxSettingsBackups caps the settings_backups ring; older snapshots are dropped first.
	MaxSettingsBackups = 20
	// backupIDLayout is RFC3339 with fixed-width nanoseconds in UTC, so IDs sort lexically in time order.
	backupIDLayout = "2006-01-02T15:04:05.000000000Z07:00"
	vaultIDBytes   = 16
)

var allBuckets = []string{
	bucketMeta, bucketSecrets, bucketEnv, bucketOverlay, bucketCache, bucketSettingsBackups,
}

var (
	ErrNotFound           = errors.New("vault: not found")
	ErrKeyNotFound        = errors.New("vault: no root key found")
	ErrKeyringUnavailable = errors.New("vault: OS keyring unavailable")
	ErrDecrypt            = errors.New("authentication failed (wrong root key or tampered value)")
	ErrNotInitialized     = errors.New("vault: not initialized")
)

// Meta is the identity of one vault file.
type Meta struct {
	Schema    string
	VaultID   string
	KID       string
	CreatedAt time.Time
}

func (m Meta) sealContext() sealContext {
	return sealContext{vaultID: m.VaultID, kid: m.KID}
}

func newMeta() (Meta, error) {
	id := make([]byte, vaultIDBytes)
	if _, err := rand.Read(id); err != nil {
		return Meta{}, fmt.Errorf("vault: mint vault_id: %w", err)
	}
	return Meta{Schema: SchemaVersion, VaultID: hex.EncodeToString(id), KID: FirstKID, CreatedAt: time.Now().UTC()}, nil
}

func createBuckets(tx *bolt.Tx) error {
	for _, name := range allBuckets {
		if _, err := tx.CreateBucketIfNotExists([]byte(name)); err != nil {
			return fmt.Errorf("vault: create bucket %s: %w", name, err)
		}
	}
	return nil
}

func writeMeta(tx *bolt.Tx, m Meta) error {
	b := tx.Bucket([]byte(bucketMeta))
	if b == nil {
		return fmt.Errorf("vault: bucket %s missing", bucketMeta)
	}
	fields := [][2]string{
		{metaSchema, m.Schema}, {metaVaultID, m.VaultID}, {metaKID, m.KID},
		{metaCreatedAt, m.CreatedAt.UTC().Format(time.RFC3339Nano)},
	}
	for _, f := range fields {
		if err := b.Put([]byte(f[0]), []byte(f[1])); err != nil {
			return fmt.Errorf("vault: write meta %s: %w", f[0], err)
		}
	}
	return nil
}

// readMeta fails with ErrNotInitialized when the file has no vault identity and rejects any other schema.
func readMeta(tx *bolt.Tx) (Meta, error) {
	b := tx.Bucket([]byte(bucketMeta))
	if b == nil || b.Get([]byte(metaVaultID)) == nil {
		return Meta{}, ErrNotInitialized
	}
	m := Meta{
		Schema:  string(b.Get([]byte(metaSchema))),
		VaultID: string(b.Get([]byte(metaVaultID))),
		KID:     string(b.Get([]byte(metaKID))),
	}
	if m.Schema != SchemaVersion {
		return Meta{}, fmt.Errorf("vault: schema %q, want %q", m.Schema, SchemaVersion)
	}
	if err := checkKeyID(m.VaultID, m.KID); err != nil {
		return Meta{}, fmt.Errorf("vault: meta: %w", err)
	}
	if raw := b.Get([]byte(metaCreatedAt)); raw != nil {
		created, err := time.Parse(time.RFC3339Nano, string(raw))
		if err != nil {
			return Meta{}, fmt.Errorf("vault: meta created_at: %w", err)
		}
		m.CreatedAt = created
	}
	return m, nil
}

func bucketOf(tx *bolt.Tx, name string) (*bolt.Bucket, error) {
	b := tx.Bucket([]byte(name))
	if b == nil {
		return nil, fmt.Errorf("vault: bucket %s missing", name)
	}
	return b, nil
}

func checkName(kind, name string) error {
	if name == "" {
		return fmt.Errorf("vault: empty %s name", kind)
	}
	return nil
}

func (s *Store) put(bucket, name string, value []byte) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b, err := bucketOf(tx, bucket)
		if err != nil {
			return err
		}
		return b.Put([]byte(name), value)
	})
}

// get copies the value out, since bbolt memory is valid only inside the transaction.
func (s *Store) get(bucket, name string) ([]byte, bool, error) {
	var out []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		b, err := bucketOf(tx, bucket)
		if err != nil {
			return err
		}
		if v := b.Get([]byte(name)); v != nil {
			out = bytes.Clone(v)
		}
		return nil
	})
	return out, out != nil, err
}

func (s *Store) remove(bucket, name string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b, err := bucketOf(tx, bucket)
		if err != nil {
			return err
		}
		if b.Get([]byte(name)) == nil {
			return fmt.Errorf("%s %q: %w", bucket, name, ErrNotFound)
		}
		return b.Delete([]byte(name))
	})
}

// Counts returns how many entries each data bucket holds, by bucket name; it reads no value.
func (s *Store) Counts() (map[string]int, error) {
	out := make(map[string]int, len(allBuckets))
	err := s.db.View(func(tx *bolt.Tx) error {
		for _, name := range allBuckets {
			if name == bucketMeta {
				continue
			}
			b, err := bucketOf(tx, name)
			if err != nil {
				return err
			}
			out[name] = b.Stats().KeyN
		}
		return nil
	})
	return out, err
}

func (s *Store) keys(bucket string) ([]string, error) {
	var names []string
	err := s.db.View(func(tx *bolt.Tx) error {
		b, err := bucketOf(tx, bucket)
		if err != nil {
			return err
		}
		return b.ForEach(func(k, _ []byte) error {
			names = append(names, string(k))
			return nil
		})
	})
	return names, err
}

// SetEnv stores a non-secret harness environment value such as PLANS_DIR.
func (s *Store) SetEnv(name, value string) error {
	if err := checkName("env", name); err != nil {
		return err
	}
	return s.put(bucketEnv, name, []byte(value))
}

func (s *Store) GetEnv(name string) (string, bool, error) {
	v, ok, err := s.get(bucketEnv, name)
	return string(v), ok, err
}

func (s *Store) DeleteEnv(name string) error {
	return s.remove(bucketEnv, name)
}

func (s *Store) AllEnv() (map[string]string, error) {
	env := map[string]string{}
	err := s.db.View(func(tx *bolt.Tx) error {
		b, err := bucketOf(tx, bucketEnv)
		if err != nil {
			return err
		}
		return b.ForEach(func(k, v []byte) error {
			env[string(k)] = string(v)
			return nil
		})
	})
	return env, err
}

// SetOverlay stores a named JSON document (providers, capabilities, routing, models, proxy-teams, agent-records).
func (s *Store) SetOverlay(name string, rawJSON []byte) error {
	if err := checkName("overlay", name); err != nil {
		return err
	}
	if !json.Valid(rawJSON) {
		return fmt.Errorf("vault: overlay %q is not valid JSON", name)
	}
	return s.put(bucketOverlay, name, bytes.Clone(rawJSON))
}

func (s *Store) GetOverlay(name string) ([]byte, bool, error) {
	return s.get(bucketOverlay, name)
}

func (s *Store) DeleteOverlay(name string) error {
	return s.remove(bucketOverlay, name)
}

func (s *Store) ListOverlays() ([]string, error) {
	return s.keys(bucketOverlay)
}

// SetCache stores an ephemeral JSON document that callers may rebuild at any time.
func (s *Store) SetCache(name string, rawJSON []byte) error {
	if err := checkName("cache", name); err != nil {
		return err
	}
	if !json.Valid(rawJSON) {
		return fmt.Errorf("vault: cache %q is not valid JSON", name)
	}
	return s.put(bucketCache, name, bytes.Clone(rawJSON))
}

func (s *Store) GetCache(name string) ([]byte, bool, error) {
	return s.get(bucketCache, name)
}

func (s *Store) DeleteCache(name string) error {
	return s.remove(bucketCache, name)
}

// SaveSettingsBackup stores a snapshot under a new timestamp ID and trims the ring to MaxSettingsBackups.
func (s *Store) SaveSettingsBackup(raw []byte) (string, error) {
	var id string
	err := s.db.Update(func(tx *bolt.Tx) error {
		b, err := bucketOf(tx, bucketSettingsBackups)
		if err != nil {
			return err
		}
		at := time.Now().UTC()
		id = at.Format(backupIDLayout)
		for b.Get([]byte(id)) != nil {
			at = at.Add(time.Nanosecond)
			id = at.Format(backupIDLayout)
		}
		if err := b.Put([]byte(id), bytes.Clone(raw)); err != nil {
			return err
		}
		return trimRing(b, MaxSettingsBackups)
	})
	if err != nil {
		return "", fmt.Errorf("vault: save settings backup: %w", err)
	}
	return id, nil
}

// trimRing deletes the lexically smallest (oldest) keys until at most limit remain.
func trimRing(b *bolt.Bucket, limit int) error {
	count := 0
	c := b.Cursor()
	for k, _ := c.First(); k != nil; k, _ = c.Next() {
		count++
	}
	for k, _ := c.First(); k != nil && count > limit; k, _ = c.First() {
		if err := c.Delete(); err != nil {
			return err
		}
		count--
	}
	return nil
}

// ListSettingsBackups returns snapshot IDs oldest first.
func (s *Store) ListSettingsBackups() ([]string, error) {
	return s.keys(bucketSettingsBackups)
}

func (s *Store) GetSettingsBackup(id string) ([]byte, error) {
	v, ok, err := s.get(bucketSettingsBackups, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("settings backup %q: %w", id, ErrNotFound)
	}
	return v, nil
}
