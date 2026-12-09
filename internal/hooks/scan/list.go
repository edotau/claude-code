package scan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/edotau/claude-code/internal/assets"
)

// CompiledSchema versions the list embedded from internal/assets/settings/deny.json.
const CompiledSchema = 1

// Entry is one named item of the compiled list: rows matched like settings.json rows, or a check built into scan.
type Entry struct {
	ID      string   `json:"id"`
	Why     string   `json:"why"`     // what it stops, one line; shown in the index
	From    string   `json:"from"`    // the rule or ruling it enforces
	Verdict string   `json:"verdict"` // deny, ask, or "deny, then ask"; a check decides, rows always deny
	Rows    []string `json:"rows,omitempty"`
	Check   string   `json:"check,omitempty"`
}

// Compiled is the list built into the binary; Proposed entries are drafts the scan never applies.
type Compiled struct {
	Schema   int     `json:"schema"`
	Deny     []Entry `json:"deny"`
	Allow    []Entry `json:"allow,omitempty"` // checks that answer allow, ahead of every ask
	Proposed []Entry `json:"proposed,omitempty"`
}

// CompiledList decodes the embedded list; a list this build cannot read is an error, never a silent empty list.
func CompiledList() (Compiled, error) {
	dec := json.NewDecoder(bytes.NewReader(assets.DenyList()))
	dec.DisallowUnknownFields()
	var list Compiled
	if err := dec.Decode(&list); err != nil {
		return Compiled{}, fmt.Errorf("compiled deny list: %w", err)
	}
	if list.Schema != CompiledSchema {
		return Compiled{}, fmt.Errorf("compiled deny list: schema %d, want %d", list.Schema, CompiledSchema)
	}
	seen := map[string]bool{}
	for _, e := range slices.Concat(list.Deny, list.Allow, list.Proposed) {
		if e.ID == "" || e.Why == "" || seen[e.ID] {
			return Compiled{}, fmt.Errorf("compiled deny list: entry %q: want a unique id and a why", e.ID)
		}
		seen[e.ID] = true
	}
	for _, e := range list.Deny {
		if (len(e.Rows) == 0) == (e.Check == "") {
			return Compiled{}, fmt.Errorf("compiled deny list: entry %q: want rows or a check, not both", e.ID)
		}
		if len(e.Rows) > 0 && e.Verdict != "deny" {
			return Compiled{}, errors.New("compiled deny list: entry " + e.ID + ": rows always deny")
		}
	}
	for _, e := range list.Allow {
		if e.Check == "" || len(e.Rows) > 0 || e.Verdict != "allow" {
			return Compiled{}, errors.New("compiled deny list: allow entry " + e.ID + ": want a check and verdict allow")
		}
	}
	return list, nil
}

// Built reports whether this build has the check an entry names; a listed check that is not built is not applied.
func Built(check string) bool {
	_, ok := checks[check]
	return ok
}
