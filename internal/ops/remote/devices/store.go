// Package devices owns the atomic, hash-only paired-device registry.
package devices

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/ops/remote/devices/proto"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

const maxRegistryBytes = 8 << 20

var (
	ErrNotFound     = errors.New("paired device not found")
	ErrExists       = errors.New("paired device already exists")
	ErrUnauthorized = errors.New("device credential not authorized")
)

// Device contains only the verifier, never the clear-text bearer token.
type Device struct {
	DeviceID      proto.DeviceID `json:"device_id"`
	TailscaleNode string         `json:"tailscale_node"`
	TailscaleUser string         `json:"tailscale_user"`
	Name          string         `json:"name"`
	Scope         proto.Scope    `json:"scope,omitempty"` // empty in older registries; reads as view
	TokenHash     string         `json:"token_hash"`
	PairedAt      time.Time      `json:"paired_at"`
	LastSeen      time.Time      `json:"last_seen"`
	Revoked       bool           `json:"revoked"`
}

func (d Device) Registration() proto.DeviceRegistration {
	return proto.DeviceRegistration{
		Schema: proto.Schema, DeviceID: d.DeviceID, TailscaleNode: d.TailscaleNode,
		TailscaleUser: d.TailscaleUser, Name: d.Name, Scope: d.Scope, PairedAt: d.PairedAt, LastSeen: d.LastSeen,
	}
}

func (d Device) validate() error {
	if err := d.DeviceID.Validate(); err != nil {
		return err
	}
	if err := proto.ValidateName(d.Name); err != nil {
		return err
	}
	hash, err := hex.DecodeString(d.TokenHash)
	if err != nil || len(hash) != sha256.Size || hex.EncodeToString(hash) != d.TokenHash {
		return errors.New("invalid device token hash")
	}
	if d.Scope != "" && d.Scope != proto.View && d.Scope != proto.Drive {
		return errors.New("invalid device scope")
	}
	if d.TailscaleNode == "" || d.PairedAt.IsZero() || d.LastSeen.Before(d.PairedAt) {
		return errors.New("invalid device identity or timestamps")
	}
	return nil
}

type registry struct {
	Schema    int        `json:"schema"`
	Devices   []Device   `json:"devices"`
	Approvals []Approval `json:"approvals,omitempty"`
}

// Store reloads under a separate lock file on every operation, including across Store instances and processes.
type Store struct {
	path string
}

// Open uses paths.StateDir when stateDir is empty. The registry and its lock are private to the host user.
func Open(stateDir string) (*Store, error) {
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	dir := filepath.Join(stateDir, "devices")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create devices directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("protect devices directory: %w", err)
	}
	s := &Store{path: filepath.Join(dir, "devices.json")}
	if err := s.transact(func(*registry) (bool, error) { return false, nil }); err != nil {
		return nil, err
	}
	return s, nil
}

// HashToken returns the SHA-256 verifier used by the registry.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Store) List() ([]Device, error) {
	var result []Device
	err := s.transact(func(doc *registry) (bool, error) {
		result = append([]Device{}, doc.Devices...)
		return false, nil
	})
	return result, err
}

// Add never replaces a record, so a revoked device cannot be reactivated by reusing its id or verifier.
func (s *Store) Add(device Device) error {
	if err := device.validate(); err != nil {
		return err
	}
	if device.Revoked {
		return errors.New("cannot register a revoked device")
	}
	device.PairedAt, device.LastSeen = device.PairedAt.UTC(), device.LastSeen.UTC()
	return s.transact(func(doc *registry) (bool, error) {
		for _, current := range doc.Devices {
			if current.DeviceID == device.DeviceID || current.TokenHash == device.TokenHash {
				return false, ErrExists
			}
		}
		doc.Devices = append(doc.Devices, device)
		return true, nil
	})
}

func (s *Store) Revoke(id proto.DeviceID) error {
	return s.transact(func(doc *registry) (bool, error) {
		for i := range doc.Devices {
			if doc.Devices[i].DeviceID == id {
				changed := !doc.Devices[i].Revoked
				doc.Devices[i].Revoked = true
				return changed, nil
			}
		}
		return false, ErrNotFound
	})
}

// Authenticate binds the token to both WhoIs identifiers and records activity at most once per minute.
func (s *Store) Authenticate(token, node, user string) (Device, error) {
	if !proto.ValidToken(token, "ccd_", 32) || node == "" {
		return Device{}, ErrUnauthorized
	}
	var result Device
	hash := HashToken(token)
	err := s.transact(func(doc *registry) (bool, error) {
		for i := range doc.Devices {
			d := &doc.Devices[i]
			match := subtle.ConstantTimeCompare([]byte(d.TokenHash), []byte(hash)) == 1
			if !match || d.Revoked || d.TailscaleNode != node || d.TailscaleUser != user {
				continue
			}
			now := time.Now().UTC()
			changed := now.Sub(d.LastSeen) >= time.Minute
			if changed {
				d.LastSeen = now
			}
			result = *d
			return changed, nil
		}
		return false, ErrUnauthorized
	})
	return result, err
}

func (s *Store) transact(fn func(*registry) (bool, error)) (err error) {
	lock, err := lockRegistry(s.path + ".lock")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	doc, missing, err := s.load()
	if err != nil {
		return err
	}
	changed, err := fn(&doc)
	changed = pruneApprovals(&doc, time.Now()) || changed
	if err != nil || (!changed && !missing) {
		return err
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode paired devices: %w", err)
	}
	if len(data)+1 > maxRegistryBytes {
		return errors.New("paired-device registry exceeds its size limit")
	}
	return fsx.WriteAtomic(s.path, append(data, '\n'), 0o600)
}

func (s *Store) load() (registry, bool, error) {
	doc := registry{Schema: proto.Schema, Devices: []Device{}}
	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return doc, true, nil
	}
	if err != nil {
		return doc, false, fmt.Errorf("open paired devices: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return doc, false, err
	}
	if info.Size() > maxRegistryBytes {
		return doc, false, errors.New("paired-device registry exceeds its size limit")
	}
	doc = registry{} // An existing document must carry schema explicitly, including an otherwise empty registry.
	decoder := json.NewDecoder(io.LimitReader(file, maxRegistryBytes+1))
	if err := decoder.Decode(&doc); err != nil {
		return doc, false, fmt.Errorf("decode paired devices: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return doc, false, errors.New("unexpected trailing data in paired devices")
	}
	return doc, false, validateRegistry(doc)
}

func validateRegistry(doc registry) error {
	if doc.Schema != proto.Schema {
		return fmt.Errorf("unsupported paired-device schema %d", doc.Schema)
	}
	ids, hashes := make(map[proto.DeviceID]bool), make(map[string]bool)
	for _, device := range doc.Devices {
		if err := device.validate(); err != nil {
			return fmt.Errorf("invalid paired device: %w", err)
		}
		if ids[device.DeviceID] || hashes[device.TokenHash] {
			return errors.New("duplicate paired device id or token hash")
		}
		ids[device.DeviceID], hashes[device.TokenHash] = true, true
	}
	for _, approval := range doc.Approvals {
		if err := approval.validate(); err != nil || hashes[approval.TokenHash] {
			return errors.New("invalid or duplicate approval")
		}
		hashes[approval.TokenHash] = true
	}
	return nil
}
