package models

import (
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
