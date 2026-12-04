package vault

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	bolt "go.etcd.io/bbolt"
)

// ExportTo writes named entries to a new vault file for ImportFrom; secrets stay sealed under the source's id and kid.
func ExportTo(src *Store, outPath string, names []string) (ImportReport, error) {
	var report ImportReport
	names = slices.Compact(slices.Sorted(slices.Values(names)))
	if len(names) == 0 || names[0] == "" {
		return report, errors.New("vault: export needs non-empty names")
	}
	if err := os.MkdirAll(filepath.Dir(outPath), dirPerm); err != nil {
		return report, fmt.Errorf("vault: create parent of %s: %w", outPath, err)
	}
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, filePerm)
	if err != nil {
		return report, fmt.Errorf("vault: export output: %w", err)
	}
	if err := f.Close(); err != nil {
		return report, fmt.Errorf("vault: export output: %w", err)
	}
	set, err := src.readSealedSet(names)
	if err == nil {
		err = writeExport(outPath, src.Meta(), set)
	}
	if err != nil {
		return report, errors.Join(err, os.Remove(outPath))
	}
	return buildReport(set, names), nil
}

// readSealedSet copies the named entries out of every data bucket; secrets stay sealed.
func (s *Store) readSealedSet(names []string) (importSet, error) {
	set := importSet{env: map[string][]byte{}, overlays: map[string][]byte{}, secrets: map[string][]byte{}}
	err := s.db.View(func(tx *bolt.Tx) error {
		copyNamed(tx, bucketEnv, names, set.env)
		copyNamed(tx, bucketOverlay, names, set.overlays)
		copyNamed(tx, bucketSecrets, names, set.secrets)
		return nil
	})
	return set, err
}

func writeExport(outPath string, meta Meta, set importSet) error {
	db, err := openDB(outPath, defaultTimeout, false)
	if err != nil {
		return err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		if err := createBuckets(tx); err != nil {
			return err
		}
		if err := writeMeta(tx, meta); err != nil {
			return err
		}
		for bucket, values := range map[string]map[string][]byte{
			bucketEnv: set.env, bucketOverlay: set.overlays, bucketSecrets: set.secrets,
		} {
			if err := putAll(tx, bucket, values); err != nil {
				return err
			}
		}
		return nil
	})
	return errors.Join(err, db.Close())
}
