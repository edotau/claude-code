// Package statefile declares versioned on-disk state formats and reads, migrates and writes them.
package statefile

import (
	"errors"
	"time"
)

// Kind classifies a persisted format by how it is written and how long it lives.
type Kind string

// Kinds of persisted state.
const (
	KindRecord  Kind = "record"
	KindLog     Kind = "log"
	KindCache   Kind = "cache"
	KindStore   Kind = "store"
	KindWire    Kind = "wire"
	KindDerived Kind = "derived"
)

// MigrateFunc rewrites raw JSON at fromVersion into fromVersion+1, stamping the new top-level "schema" value.
type MigrateFunc func(fromVersion int, raw []byte) ([]byte, error)

// Format declares one persisted file format; Glob is the state-relative path pattern its files live under.
type Format struct {
	Name    string
	Owner   string
	Kind    Kind
	Glob    string
	Version int
	Clean   bool
	Keep    time.Duration
	Migrate MigrateFunc
}

// Sentinel errors returned (wrapped) by the registry and the file helpers.
var (
	ErrUnknownFormat   = errors.New("statefile: unknown format")
	ErrNewerSchema     = errors.New("statefile: schema is newer than this build supports")
	ErrDuplicateFormat = errors.New("statefile: duplicate format")
	ErrInvalidSchema   = errors.New("statefile: invalid schema")
)
