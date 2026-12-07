package toolset

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/edotau/claude-code/internal/core/capability"
)

// overlayDoc is the overlay document: "capabilities" maps id to a row or null; "items" lists rows like capability.Set.
type overlayDoc struct {
	Schema       int             `json:"schema"`
	Capabilities json.RawMessage `json:"capabilities"`
	Items        json.RawMessage `json:"items"`
}

// overlayEntry is one overlay row in document order; remove means the row was null.
type overlayEntry struct {
	id     string
	remove bool
	toggle bool // the row has no kind: only its enabled flag changes on the existing row
	row    capability.Capability
}

// Load merges defaults and overlay: same id replaces in place, null removes, no kind toggles enabled, new ids append.
func Load(defaults []capability.Capability, overlayJSON []byte) (capability.Set, error) {
	rows, err := baseRows(defaults)
	if err != nil {
		return capability.Set{}, err
	}
	entries, err := parseOverlay(overlayJSON)
	if err != nil {
		return capability.Set{}, err
	}
	for _, e := range entries {
		if rows, err = apply(rows, e); err != nil {
			return capability.Set{}, err
		}
	}
	return capability.Set{Schema: Schema, Items: rows}, nil
}

// OverlayName is the vault overlay that carries the capability overlay document.
const OverlayName = "capabilities"

// OverlayReader is the part of the vault store LoadFromVault needs; *vault.Store satisfies it.
type OverlayReader interface {
	GetOverlay(name string) ([]byte, bool, error)
}

// LoadFromVault reads the "capabilities" overlay from the vault; a nil reader or a missing overlay means none.
func LoadFromVault(defaults []capability.Capability, store OverlayReader) (capability.Set, error) {
	if store == nil {
		return Load(defaults, nil)
	}
	overlay, _, err := store.GetOverlay(OverlayName)
	if err != nil {
		return capability.Set{}, fmt.Errorf("toolset: read overlay %q: %w", OverlayName, err)
	}
	return Load(defaults, overlay)
}

// baseRows copies and validates the defaults, refusing duplicate ids rather than keeping either silently.
func baseRows(defaults []capability.Capability) ([]capability.Capability, error) {
	rows := make([]capability.Capability, 0, len(defaults))
	seen := make(map[string]bool, len(defaults))
	for _, c := range defaults {
		if err := validate(c); err != nil {
			return nil, fmt.Errorf("toolset: default %q: %w", c.ID, err)
		}
		if seen[c.ID] {
			return nil, fmt.Errorf("toolset: default %q declared twice", c.ID)
		}
		seen[c.ID] = true
		rows = append(rows, clone(c))
	}
	return rows, nil
}

// apply performs one overlay entry against the rows, keeping the position of a replaced row.
func apply(rows []capability.Capability, e overlayEntry) ([]capability.Capability, error) {
	i := slices.IndexFunc(rows, func(c capability.Capability) bool { return c.ID == e.id })
	switch {
	case e.remove:
		if i >= 0 {
			rows = slices.Delete(rows, i, i+1)
		}
		return rows, nil
	case e.toggle:
		if i < 0 {
			return nil, fmt.Errorf("toolset: overlay %q sets only enabled but no row has that id", e.id)
		}
		rows[i].Enabled = e.row.Enabled
		return rows, nil
	case i >= 0:
		rows[i] = e.row
		return rows, nil
	}
	return append(rows, e.row), nil
}

// parseOverlay reads either overlay form; an empty or whitespace-only overlay changes nothing.
func parseOverlay(data []byte) ([]overlayEntry, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var doc overlayDoc
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("toolset: overlay: %w", err)
	}
	if dec.More() {
		return nil, errors.New("toolset: overlay: trailing data after the document")
	}
	if doc.Schema != 0 && doc.Schema != Schema {
		return nil, fmt.Errorf("toolset: overlay schema %d, want %d", doc.Schema, Schema)
	}
	var entries []overlayEntry
	if err := keyedEntries(doc.Capabilities, &entries); err != nil {
		return nil, err
	}
	if err := listEntries(doc.Items, &entries); err != nil {
		return nil, err
	}
	if err := uniqueIDs(entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// keyedEntries walks the "capabilities" object with a token decoder so new ids keep their document order.
func keyedEntries(raw json.RawMessage, out *[]overlayEntry) error {
	if isNull(raw) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errors.New("toolset: overlay capabilities must be an object keyed by id")
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("toolset: overlay capabilities: %w", err)
		}
		id, _ := tok.(string)
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return fmt.Errorf("toolset: overlay %q: %w", id, err)
		}
		e, err := decodeEntry(id, val)
		if err != nil {
			return err
		}
		*out = append(*out, e)
	}
	return nil
}

// listEntries reads the "items" array; each row must carry its own id.
func listEntries(raw json.RawMessage, out *[]overlayEntry) error {
	if isNull(raw) {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return fmt.Errorf("toolset: overlay items must be an array: %w", err)
	}
	for n, item := range items {
		var head struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(item, &head); err != nil || head.ID == "" {
			return fmt.Errorf("toolset: overlay items[%d] needs an id", n)
		}
		e, err := decodeEntry(head.ID, item)
		if err != nil {
			return err
		}
		*out = append(*out, e)
	}
	return nil
}

// decodeEntry turns one raw row into an entry: null removes, no kind toggles, anything else replaces whole.
func decodeEntry(id string, raw json.RawMessage) (overlayEntry, error) {
	if id == "" {
		return overlayEntry{}, errors.New("toolset: overlay entry with an empty id")
	}
	if isNull(raw) {
		return overlayEntry{id: id, remove: true}, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return overlayEntry{}, fmt.Errorf("toolset: overlay %q must be an object or null: %w", id, err)
	}
	if _, hasKind := fields["kind"]; !hasKind {
		return toggleEntry(id, fields)
	}
	row, err := decodeRow(raw)
	if err != nil {
		return overlayEntry{}, fmt.Errorf("toolset: overlay %q: %w", id, err)
	}
	if row.ID != "" && row.ID != id {
		return overlayEntry{}, fmt.Errorf("toolset: overlay key %q holds a row with id %q", id, row.ID)
	}
	row.ID = id
	if _, set := fields["enabled"]; !set {
		row.Enabled = true
	}
	if err := validate(row); err != nil {
		return overlayEntry{}, fmt.Errorf("toolset: overlay %q: %w", id, err)
	}
	return overlayEntry{id: id, row: row}, nil
}

// toggleEntry accepts a row that names only id and enabled; any other field without a kind is refused as ambiguous.
func toggleEntry(id string, fields map[string]json.RawMessage) (overlayEntry, error) {
	raw, ok := fields["enabled"]
	if !ok {
		return overlayEntry{}, fmt.Errorf("toolset: overlay %q has neither kind nor enabled", id)
	}
	for name := range fields {
		if name != "enabled" && name != "id" {
			return overlayEntry{}, fmt.Errorf("toolset: overlay %q sets %q without kind; give the whole row", id, name)
		}
	}
	var enabled bool
	if err := json.Unmarshal(raw, &enabled); err != nil {
		return overlayEntry{}, fmt.Errorf("toolset: overlay %q enabled: %w", id, err)
	}
	return overlayEntry{id: id, toggle: true, row: capability.Capability{ID: id, Enabled: enabled}}, nil
}

// decodeRow decodes a full row strictly so a misspelt field is an error, not a silently empty value.
func decodeRow(raw json.RawMessage) (capability.Capability, error) {
	var row capability.Capability
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&row); err != nil {
		return capability.Capability{}, err
	}
	return row, nil
}

// uniqueIDs refuses an overlay that names one id twice, which would otherwise make the result order-dependent.
func uniqueIDs(entries []overlayEntry) error {
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		if seen[e.id] {
			return fmt.Errorf("toolset: overlay names %q more than once", e.id)
		}
		seen[e.id] = true
	}
	return nil
}

// validate checks the enums of one full row; it does not check that commands exist.
func validate(c capability.Capability) error {
	if err := validateHead(c); err != nil {
		return err
	}
	return validateLists(c)
}

// validateHead checks the row's id and scalar enums.
func validateHead(c capability.Capability) error {
	switch {
	case c.ID == "":
		return errors.New("empty id")
	case !c.Kind.Valid():
		return fmt.Errorf("unknown kind %q", c.Kind)
	case !c.Access.Valid():
		return fmt.Errorf("unknown access %q", c.Access)
	case c.Transport != "" && !c.Transport.Valid():
		return fmt.Errorf("unknown transport %q", c.Transport)
	}
	return nil
}

// validateLists checks the runners, agents and tools a row names.
func validateLists(c capability.Capability) error {
	for _, r := range c.Runners {
		if !r.Valid() {
			return fmt.Errorf("unknown runner %q", r)
		}
	}
	for _, a := range c.Agents {
		if !a.Valid() {
			return fmt.Errorf("unknown agent %q", a)
		}
	}
	for _, t := range c.Tools {
		if t.Name == "" || !t.Access.Valid() {
			return fmt.Errorf("tool %q needs a name and a known access", t.Name)
		}
	}
	return nil
}

// clone copies the row's slices and map so callers editing the defaults cannot change a loaded set.
func clone(c capability.Capability) capability.Capability {
	c.Args = slices.Clone(c.Args)
	c.Check = slices.Clone(c.Check)
	c.Tools = slices.Clone(c.Tools)
	c.Runners = slices.Clone(c.Runners)
	c.Agents = slices.Clone(c.Agents)
	c.Env = maps.Clone(c.Env)
	return c
}

// isNull reports an absent or JSON null raw value.
func isNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}
