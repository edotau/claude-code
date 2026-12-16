package statefile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/openitems"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

func openItemsPath(dir, session string) (string, error) {
	if session == "" || session == "." || session == ".." || strings.ContainsAny(session, `/\`) {
		return "", fmt.Errorf("statefile: %q is not a session id", session)
	}
	return filepath.Join(dir, session+".json"), nil
}

// ReadOpenItems returns session's ledger from <dir>/<session>.json; a missing file is an empty ledger.
func ReadOpenItems(dir, session string) (openitems.Ledger, error) {
	empty := openitems.Ledger{Schema: openitems.Schema, Session: session}
	path, err := openItemsPath(dir, session)
	if err != nil {
		return empty, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, err
	}
	var l openitems.Ledger
	if err := json.Unmarshal(raw, &l); err != nil {
		return empty, fmt.Errorf("open items %s: %w", path, err)
	}
	l.Schema, l.Session = openitems.Schema, session
	return l, nil
}

// WriteOpenItems atomically writes l to <dir>/<session>.json with mode 0600.
func WriteOpenItems(dir string, l openitems.Ledger) error {
	path, err := openItemsPath(dir, l.Session)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	l.Schema = openitems.Schema
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteAtomicNoSync(path, data, 0o600)
}
