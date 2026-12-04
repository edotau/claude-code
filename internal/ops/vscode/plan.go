package vscode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

type Action string

const (
	Add    Action = "add"
	Change Action = "change"
	Keep   Action = "keep"
	Remove Action = "remove"
)

// Desired explicitly defines ownership for this call; omitted keys are never inferred to be harness-managed.
type Desired struct {
	Settings  map[string]any
	Remove    []string
	Models    *reach.Inventory // Nil leaves the picker alone; an empty inventory writes an empty array.
	PickerKey string           // Required with Models because the consuming extension owns the setting name.
}

// Edit uses raw JSON to distinguish a present null from an absent value without losing numeric precision.
type Edit struct {
	Key        string
	OldPresent bool
	OldValue   json.RawMessage
	NewValue   json.RawMessage
	Action     Action
}

// ChangePlan keeps its snapshot private so rendering or mutating an Edit cannot change what Apply writes.
type ChangePlan struct {
	path    string
	before  []byte
	after   []byte
	existed bool
	mode    os.FileMode
	edits   []Edit
}

func (p ChangePlan) Path() string { return p.path }

func (p ChangePlan) Edits() []Edit {
	out := slices.Clone(p.edits)
	for i := range out {
		out[i].OldValue = bytes.Clone(out[i].OldValue)
		out[i].NewValue = bytes.Clone(out[i].NewValue)
	}
	return out
}

func Plan(path string, desired Desired) (ChangePlan, error) {
	if path == "" {
		return ChangePlan{}, errors.New("vscode: settings path is required")
	}
	target, err := fsx.Canonical(path)
	if err != nil {
		return ChangePlan{}, err
	}
	before, existed, mode, err := readSettings(target)
	if err != nil {
		return ChangePlan{}, err
	}
	raw := before
	if len(bytes.TrimSpace(vendorcfg.StripJSONC(raw))) == 0 {
		raw = append(bytes.Clone(raw), '\n', '{', '}', '\n')
	}
	tree, err := parseSettings(raw)
	if err != nil {
		return ChangePlan{}, err
	}
	values, err := desiredValues(desired)
	if err != nil {
		return ChangePlan{}, err
	}
	p := ChangePlan{path: target, before: before, after: raw, existed: existed, mode: mode}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		edit, err := describeEdit(key, tree, values[key])
		if err != nil {
			return ChangePlan{}, err
		}
		p.edits = append(p.edits, edit)
		if edit.Action == Keep {
			continue
		}
		p.after, err = vendorcfg.SpliceJSON(p.after, []string{key}, values[key])
		if err != nil {
			return ChangePlan{}, fmt.Errorf("vscode: splice %q: %w", key, err)
		}
	}
	p.after = retainComments(before, p.after)
	if !p.changed() {
		p.after = before
	}
	return p, nil
}

func desiredValues(desired Desired) (map[string]any, error) {
	values := make(map[string]any, len(desired.Settings)+len(desired.Remove)+1)
	for key, value := range desired.Settings {
		values[key] = value
	}
	if desired.Models != nil {
		if desired.PickerKey == "" {
			return nil, errors.New("vscode: picker key is required with models")
		}
		if _, ok := values[desired.PickerKey]; ok {
			return nil, errors.New("vscode: picker key also appears in settings")
		}
		values[desired.PickerKey] = BuildPicker(*desired.Models)
	}
	for key, value := range values {
		normalized, err := normalize(value)
		if err != nil {
			return nil, fmt.Errorf("vscode: encode setting %q: %w", key, err)
		}
		values[key] = normalized
	}
	for _, key := range desired.Remove {
		if _, ok := values[key]; ok {
			return nil, fmt.Errorf("vscode: duplicate desired key %q", key)
		}
		values[key] = vendorcfg.Remove{}
	}
	return values, nil
}

func describeEdit(key string, tree map[string]any, value any) (Edit, error) {
	old, present := tree[key]
	edit := Edit{Key: key, OldPresent: present, Action: Keep}
	var err error
	if present {
		edit.OldValue, err = json.Marshal(old)
		if err != nil {
			return Edit{}, err
		}
	}
	if _, remove := value.(vendorcfg.Remove); remove {
		if present {
			edit.Action = Remove
		}
		return edit, nil
	}
	edit.NewValue, err = json.Marshal(value)
	if err != nil {
		return Edit{}, fmt.Errorf("vscode: encode setting %q: %w", key, err)
	}
	if !present {
		edit.Action = Add
	} else if !bytes.Equal(edit.OldValue, edit.NewValue) {
		edit.Action = Change
	}
	return edit, nil
}

// The splicer compares decoded trees; normalize structs and raw JSON without rounding numbers.
func normalize(value any) (any, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var normalized any
	if err := decoder.Decode(&normalized); err != nil {
		return nil, err
	}
	return normalized, nil
}

func parseSettings(raw []byte) (map[string]any, error) {
	plain := bytes.TrimSpace(vendorcfg.StripJSONC(raw))
	if !json.Valid(plain) || len(plain) == 0 || plain[0] != '{' {
		return nil, errors.New("vscode: settings must contain one JSONC object")
	}
	return vendorcfg.ParseTree(vendorcfg.FormatJSONC, raw)
}

func readSettings(path string) ([]byte, bool, os.FileMode, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, 0o600, nil
	}
	if err != nil {
		return nil, false, 0, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, false, 0, err
	}
	return raw, true, info.Mode().Perm(), nil
}

func (p ChangePlan) changed() bool {
	for _, edit := range p.edits {
		if edit.Action != Keep {
			return true
		}
	}
	return false
}
