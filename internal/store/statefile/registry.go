package statefile

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// schemaField is the top-level JSON key every versioned document carries.
const schemaField = "schema"

// Registry holds the declared formats; callers build one explicitly and pass it where files are read or written.
type Registry struct {
	mu      sync.RWMutex
	formats map[string]Format
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{formats: make(map[string]Format)}
}

// Register adds f, rejecting an empty name, a version below 1 and a name that is already registered.
func (r *Registry) Register(f Format) error {
	if strings.TrimSpace(f.Name) == "" {
		return fmt.Errorf("register format: empty name: %w", ErrInvalidSchema)
	}
	if f.Version < 1 {
		return fmt.Errorf("register format %q: version %d < 1: %w", f.Name, f.Version, ErrInvalidSchema)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.formats[f.Name]; ok {
		return fmt.Errorf("register format %q: %w", f.Name, ErrDuplicateFormat)
	}
	r.formats[f.Name] = f
	return nil
}

// Lookup returns the format registered under name.
func (r *Registry) Lookup(name string) (Format, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	f, ok := r.formats[name]
	return f, ok
}

// All returns a copy of every registered format sorted by name.
func (r *Registry) All() []Format {
	r.mu.RLock()
	out := make([]Format, 0, len(r.formats))
	for _, f := range r.formats {
		out = append(out, f)
	}
	r.mu.RUnlock()
	slices.SortFunc(out, func(a, b Format) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (r *Registry) format(name string) (Format, error) {
	f, ok := r.Lookup(name)
	if !ok {
		return Format{}, fmt.Errorf("format %q: %w", name, ErrUnknownFormat)
	}
	return f, nil
}

// Decode migrates raw one version at a time into dst and returns the original schema; newer files get ErrNewerSchema.
func (r *Registry) Decode(name string, raw []byte, dst any) (int, error) {
	f, err := r.format(name)
	if err != nil {
		return 0, err
	}
	original, err := peekSchema(raw)
	if err != nil {
		return 0, fmt.Errorf("decode %q: %w", name, err)
	}
	if original > f.Version {
		return original, fmt.Errorf("decode %q: schema %d > supported %d: %w",
			name, original, f.Version, ErrNewerSchema)
	}
	current, err := migrate(f, original, raw)
	if err != nil {
		return original, fmt.Errorf("decode %q: %w", name, err)
	}
	if err := json.Unmarshal(current, dst); err != nil {
		return original, fmt.Errorf("decode %q: unmarshal: %w", name, err)
	}
	return original, nil
}

// migrate applies f.Migrate once per version step and checks each step stamps the version it claims to produce.
func migrate(f Format, from int, raw []byte) ([]byte, error) {
	current := raw
	for version := from; version < f.Version; version++ {
		if f.Migrate == nil {
			return nil, fmt.Errorf("schema %d < %d without a migration: %w", version, f.Version, ErrInvalidSchema)
		}
		next, err := f.Migrate(version, current)
		if err != nil {
			return nil, fmt.Errorf("migrate schema %d -> %d: %w", version, version+1, err)
		}
		got, err := peekSchema(next)
		if err != nil {
			return nil, fmt.Errorf("migrate schema %d -> %d: %w", version, version+1, err)
		}
		if got != version+1 {
			return nil, fmt.Errorf("migrate schema %d -> %d produced schema %d: %w",
				version, version+1, got, ErrInvalidSchema)
		}
		current = next
	}
	return current, nil
}

// Encode marshals v as indented JSON plus newline, refusing a top-level schema other than the registered version.
func (r *Registry) Encode(name string, v any) ([]byte, error) {
	f, err := r.format(name)
	if err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode %q: marshal: %w", name, err)
	}
	present, version, err := readSchema(data)
	if err != nil {
		return nil, fmt.Errorf("encode %q: %w", name, err)
	}
	if !present || version != f.Version {
		return nil, fmt.Errorf("encode %q: schema must be %d: %w", name, f.Version, ErrInvalidSchema)
	}
	return append(data, '\n'), nil
}

// peekSchema returns the top-level schema version; an object without one is a pre-versioning file at version 1.
func peekSchema(raw []byte) (int, error) {
	present, version, err := readSchema(raw)
	if err != nil {
		return 0, err
	}
	if !present {
		return 1, nil
	}
	return version, nil
}

// readSchema requires raw to be a JSON object and validates any schema field it carries as an integer >= 1.
func readSchema(raw []byte) (bool, int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false, 0, fmt.Errorf("document is not a JSON object: %w", ErrInvalidSchema)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return false, 0, fmt.Errorf("document is not a JSON object: %w: %w", ErrInvalidSchema, err)
	}
	field, ok := top[schemaField]
	if !ok {
		return false, 0, nil
	}
	var version int
	if err := json.Unmarshal(field, &version); err != nil || bytes.Equal(bytes.TrimSpace(field), []byte("null")) {
		return true, 0, fmt.Errorf("schema %s is not an integer: %w", field, ErrInvalidSchema)
	}
	if version < 1 {
		return true, 0, fmt.Errorf("schema %d < 1: %w", version, ErrInvalidSchema)
	}
	return true, version, nil
}
