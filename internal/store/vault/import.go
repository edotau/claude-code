package vault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	bolt "go.etcd.io/bbolt"
)

// ImportReport lists what ImportFrom copied, by bucket, and the requested names it could not copy.
type ImportReport struct {
	Secrets  []string
	Overlays []string
	Env      []string
	Skipped  []string
}

// importSet is what was read from the source vault; secrets hold plaintext only until written to dst.
type importSet struct {
	env      map[string][]byte
	overlays map[string][]byte
	secrets  map[string][]byte
}

func (set *importSet) wipe() {
	for _, v := range set.secrets {
		clear(v)
	}
}

// ImportFrom copies each name from every source bucket holding it; secrets need srcKey, the source root key.
func ImportFrom(ctx context.Context, dst *Store, srcPath string, srcKey []byte, names []string) (ImportReport, error) {
	var report ImportReport
	if dst == nil {
		return report, errors.New("vault: import needs a destination vault")
	}
	names = slices.Compact(slices.Sorted(slices.Values(names)))
	if len(names) == 0 || names[0] == "" {
		return report, errors.New("vault: import needs non-empty names")
	}
	if err := checkDistinct(dst.Path(), srcPath); err != nil {
		return report, err
	}
	src, err := openDB(srcPath, defaultTimeout, true)
	if err != nil {
		return report, err
	}
	set, err := readImportSet(src, srcKey, names)
	err = errors.Join(err, src.Close())
	defer set.wipe()
	if err != nil {
		return report, err
	}
	if err := dst.writeImportSet(ctx, set); err != nil {
		return report, err
	}
	return buildReport(set, names), nil
}

func checkDistinct(dstPath, srcPath string) error {
	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		return fmt.Errorf("vault: import source: %w", err)
	}
	dstInfo, err := os.Stat(dstPath)
	if err == nil && os.SameFile(srcInfo, dstInfo) {
		return errors.New("vault: import source is the destination vault")
	}
	return nil
}

func readImportSet(src *bolt.DB, srcKey []byte, names []string) (importSet, error) {
	set := importSet{env: map[string][]byte{}, overlays: map[string][]byte{}, secrets: map[string][]byte{}}
	err := src.View(func(tx *bolt.Tx) error {
		meta, err := readMeta(tx)
		if err != nil {
			return fmt.Errorf("vault: import source: %w", err)
		}
		copyNamed(tx, bucketEnv, names, set.env)
		copyNamed(tx, bucketOverlay, names, set.overlays)
		for name, raw := range set.overlays {
			if !json.Valid(raw) {
				return fmt.Errorf("vault: import source overlay %q is not valid JSON", name)
			}
		}
		if srcKey == nil {
			return nil
		}
		sealed := map[string][]byte{}
		copyNamed(tx, bucketSecrets, names, sealed)
		for name, raw := range sealed {
			plaintext, err := openSealed(srcKey, meta.sealContext(), name, raw)
			if err != nil {
				return fmt.Errorf("vault: import source: %w", err)
			}
			set.secrets[name] = plaintext
		}
		return nil
	})
	return set, err
}

// copyNamed copies values out of the transaction; a missing bucket simply contributes nothing.
func copyNamed(tx *bolt.Tx, bucket string, names []string, into map[string][]byte) {
	b := tx.Bucket([]byte(bucket))
	if b == nil {
		return
	}
	for _, name := range names {
		if v := b.Get([]byte(name)); v != nil {
			into[name] = bytes.Clone(v)
		}
	}
}

// writeImportSet writes every imported entry in one transaction, so a failed import changes nothing.
func (s *Store) writeImportSet(ctx context.Context, set importSet) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var key []byte
	if len(set.secrets) > 0 {
		var err error
		if key, _, err = s.rootKeyLocked(ctx); err != nil {
			return err
		}
	}
	sc := s.meta.sealContext()
	return s.db.Update(func(tx *bolt.Tx) error {
		if err := putAll(tx, bucketEnv, set.env); err != nil {
			return err
		}
		if err := putAll(tx, bucketOverlay, set.overlays); err != nil {
			return err
		}
		sealed := make(map[string][]byte, len(set.secrets))
		for name, plaintext := range set.secrets {
			raw, err := seal(key, sc, name, plaintext)
			if err != nil {
				return err
			}
			sealed[name] = raw
		}
		return putAll(tx, bucketSecrets, sealed)
	})
}

func putAll(tx *bolt.Tx, bucket string, values map[string][]byte) error {
	b, err := bucketOf(tx, bucket)
	if err != nil {
		return err
	}
	for name, v := range values {
		if err := b.Put([]byte(name), v); err != nil {
			return fmt.Errorf("vault: import %s %q: %w", bucket, name, err)
		}
	}
	return nil
}

func buildReport(set importSet, names []string) ImportReport {
	var report ImportReport
	for _, name := range names {
		copied := false
		if _, ok := set.env[name]; ok {
			report.Env, copied = append(report.Env, name), true
		}
		if _, ok := set.overlays[name]; ok {
			report.Overlays, copied = append(report.Overlays, name), true
		}
		if _, ok := set.secrets[name]; ok {
			report.Secrets, copied = append(report.Secrets, name), true
		}
		if !copied {
			report.Skipped = append(report.Skipped, name)
		}
	}
	return report
}
