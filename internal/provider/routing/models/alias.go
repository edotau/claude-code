package models

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
)

// ErrUnserved marks a missing requested model; suggestions are diagnostic, never automatic substitutions.
var ErrUnserved = errors.New("requested model is not served")

// UnservedError includes at most three nearby IDs from the caller's closed set.
type UnservedError struct {
	Model   route.ModelID
	Nearest []route.ModelID
}

func (e *UnservedError) Error() string {
	if len(e.Nearest) == 0 {
		return fmt.Sprintf("%s: %q; no served model IDs in the requested scope", ErrUnserved, e.Model)
	}
	ids := make([]string, len(e.Nearest))
	for i, id := range e.Nearest {
		ids[i] = string(id)
	}
	return fmt.Sprintf("%s: %q; nearest served IDs: %s", ErrUnserved, e.Model, strings.Join(ids, ", "))
}

func (e *UnservedError) Unwrap() error { return ErrUnserved }

// ValidatePlainModelID rejects routing prefixes while preserving valid model namespaces.
func ValidatePlainModelID(value string) error {
	if !route.ModelID(value).Valid() {
		return fmt.Errorf("model %q must be a plain model ID; pass provider and profile as separate selectors", value)
	}
	return nil
}

func (c *Catalog) addAlias(alias string, id route.ModelID) error {
	if err := ValidatePlainModelID(alias); err != nil {
		return err
	}
	if _, ok := c.rows[id]; !ok {
		return fmt.Errorf("alias %q refers to unknown model %q", alias, id)
	}
	if _, exists := c.rows[route.ModelID(alias)]; exists && alias != string(id) {
		return fmt.Errorf("alias %q shadows a canonical model ID", alias)
	}
	if previous, exists := c.aliases[alias]; exists && previous != id {
		return fmt.Errorf("alias %q names both %q and %q", alias, previous, id)
	}
	c.aliases[alias] = id
	return nil
}

// CLIAlias is a model name a vendor CLI resolves by itself (Claude's default, best, opusplan). A launch plans Model,
// and each of Also, on the session's own provider and profile. Every field is required, Also and Pass included.
type CLIAlias struct {
	Name  string          `json:"name"`
	Agent route.AgentID   `json:"agent"`
	Model route.ModelID   `json:"model"`
	Also  []route.ModelID `json:"also"` // further models the alias runs; the session's route must serve them too
	Pass  bool            `json:"pass"` // hand the CLI the alias itself: only it can act on it (a plan/execute split)
}

// UnmarshalJSON refuses a row that leaves any field out or adds one, so no alias leans on a default.
func (a *CLIAlias) UnmarshalJSON(raw []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return err
	}
	for _, k := range []string{"name", "agent", "model", "also", "pass"} {
		if v, ok := keys[k]; !ok || bytes.Equal(v, []byte("null")) {
			return fmt.Errorf("cli alias %s: missing %q", keys["name"], k)
		}
	}
	type plain CLIAlias
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode((*plain)(a))
}

func cliAliasKey(agent route.AgentID, name string) string { return string(agent) + "\x00" + name }

// addCLIAliases publishes the rows after checking each names real catalog models and shadows no model id or alias.
func (c *Catalog) addCLIAliases(rows []CLIAlias) error {
	for _, row := range rows {
		_, shadows := c.Canonical(row.Name)
		_, repeated := c.cli[cliAliasKey(row.Agent, row.Name)]
		if ValidatePlainModelID(row.Name) != nil || !row.Agent.Valid() || shadows || repeated {
			return fmt.Errorf("cli alias %q for %q: invalid, repeated, or shadows a model id or alias", row.Name, row.Agent)
		}
		for _, id := range append([]route.ModelID{row.Model}, row.Also...) {
			if _, ok := c.rows[id]; !ok {
				return fmt.Errorf("cli alias %q refers to unknown model %q", row.Name, id)
			}
		}
		if slices.Contains(row.Also, row.Model) {
			return fmt.Errorf("cli alias %q lists its own model %q again", row.Name, row.Model)
		}
		row.Also = slices.Clone(row.Also)
		c.cli[cliAliasKey(row.Agent, row.Name)] = row
	}
	return nil
}

// CLIAlias returns the agent's own alias row for name; false for a model id, a catalog alias or an unknown name.
func (c *Catalog) CLIAlias(agent route.AgentID, name string) (CLIAlias, bool) {
	if c == nil {
		return CLIAlias{}, false
	}
	row, ok := c.cli[cliAliasKey(agent, name)]
	row.Also = slices.Clone(row.Also)
	return row, ok
}

func (c *Catalog) standardAliases() error {
	defaults := []struct{ alias, id string }{
		{"fable", "claude-fable-5-2"},
		{"opus", "claude-opus-5-5"},
		{"sonnet", "claude-sonnet-5-5"},
		{"haiku", "claude-haiku-5-5"},
	}
	for _, pair := range defaults {
		_, present := c.rows[route.ModelID(pair.id)]
		_, configured := c.aliases[pair.alias]
		if present && !configured {
			if err := c.addAlias(pair.alias, route.ModelID(pair.id)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Unserved ranks only supplied served IDs, using edit distance then lexical order for deterministic ties.
func Unserved(model route.ModelID, served []route.ModelID) *UnservedError {
	type neighbor struct {
		id       route.ModelID
		distance int
	}
	seen := make(map[route.ModelID]bool)
	var ranked []neighbor
	for _, id := range served {
		if !id.Valid() || seen[id] {
			continue
		}
		seen[id] = true
		ranked = append(ranked, neighbor{id, editDistance(string(model), string(id))})
	}
	slices.SortFunc(ranked, func(a, b neighbor) int {
		if a.distance != b.distance {
			return a.distance - b.distance
		}
		return strings.Compare(string(a.id), string(b.id))
	})
	err := &UnservedError{Model: model}
	for _, item := range ranked[:min(3, len(ranked))] {
		err.Nearest = append(err.Nearest, item.id)
	}
	return err
}

func editDistance(a, b string) int {
	left, right := []rune(strings.ToLower(a)), []rune(strings.ToLower(b))
	previous := make([]int, len(right)+1)
	for j := range previous {
		previous[j] = j
	}
	for i, x := range left {
		diagonal := previous[0]
		previous[0] = i + 1
		for j, y := range right {
			cost := 1
			if x == y {
				cost = 0
			}
			old := previous[j+1]
			previous[j+1] = min(previous[j]+1, old+1, diagonal+cost)
			diagonal = old
		}
	}
	return previous[len(right)]
}
