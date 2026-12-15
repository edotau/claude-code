// Package models owns static model facts; inventory membership is decided separately by reach.Inventory.
package models

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
)

// ModelMeta contains static limits; zero limits mean unknown, never unlimited.
type ModelMeta struct {
	ID     route.ModelID `json:"id"`
	Family string        `json:"family"`
	// Tier is empty for a facts-only row that no tier ask ever selects.
	Tier route.Tier `json:"tier,omitempty"`
	Wire route.Wire `json:"wire"`
	// ContextWindow is the largest prompt the endpoint accepts, as measured; a window shared with the output counts whole.
	ContextWindow int                `json:"context_window,omitempty"`
	MaxOutput     int                `json:"max_output,omitempty"`
	Reasoning     bool               `json:"reasoning"`
	Thinking      route.ThinkingMode `json:"thinking,omitempty"`
	// SchemaDrop lists tool-schema keywords the endpoint rejects with 400.
	SchemaDrop []string `json:"schema_drop,omitempty"`
	// MinEffort is the lowest reasoning effort accepted; "none" is a 400.
	MinEffort route.Effort `json:"min_effort,omitempty"`
	// NoStore marks a chat endpoint that rejects the `store` field with 400.
	NoStore bool `json:"no_store,omitempty"`
	// FixedEffort marks a responses model that refuses a change of effort inside a conversation with 400.
	FixedEffort bool `json:"fixed_effort,omitempty"`
	// ContentParts marks a chat endpoint that answers with content as typed parts.
	ContentParts bool `json:"content_parts,omitempty"`
	// TextCalls marks a model that at times writes a tool call as text, or sends one in the same chunk as its reasoning.
	TextCalls bool     `json:"text_calls,omitempty"`
	Aliases   []string `json:"aliases,omitempty"`
}

// Catalog is immutable after construction; cli is keyed by agent and name. Returned rows and alias slices are copies.
type Catalog struct {
	rows    map[route.ModelID]ModelMeta
	aliases map[string]route.ModelID
	cli     map[string]CLIAlias
}

// NewCatalog validates all rows before publishing the catalog.
func NewCatalog(rows []ModelMeta) (*Catalog, error) {
	c := &Catalog{
		rows: make(map[route.ModelID]ModelMeta), aliases: make(map[string]route.ModelID), cli: make(map[string]CLIAlias),
	}
	for _, row := range rows {
		if err := validateMeta(row); err != nil {
			return nil, err
		}
		if _, exists := c.rows[row.ID]; exists {
			return nil, fmt.Errorf("duplicate model %q", row.ID)
		}
		row.Aliases, row.SchemaDrop = slices.Clone(row.Aliases), slices.Clone(row.SchemaDrop)
		c.rows[row.ID] = row
	}
	for _, row := range rows {
		for _, alias := range row.Aliases {
			if err := c.addAlias(alias, row.ID); err != nil {
				return nil, err
			}
		}
	}
	if err := c.standardAliases(); err != nil {
		return nil, err
	}
	return c, nil
}

// catalogDocument is the versioned catalog file; CLIAliases are names a vendor CLI resolves itself (see CLIAlias).
type catalogDocument struct {
	Schema     int                      `json:"schema"`
	Models     []ModelMeta              `json:"models"`
	Aliases    map[string]route.ModelID `json:"aliases,omitempty"`
	CLIAliases []CLIAlias               `json:"cli_aliases,omitempty"`
}

// SchemaJSON renders the JSON Schema for model catalog documents via google/jsonschema-go.
func SchemaJSON() ([]byte, error) {
	s, err := jsonschema.For[catalogDocument](nil)
	if err != nil {
		return nil, fmt.Errorf("model catalog: build schema: %w", err)
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("model catalog: marshal schema: %w", err)
	}
	return append(raw, '\n'), nil
}

// LoadJSON accepts an array or a versioned {schema, models, aliases} document, rejecting unknown fields.
func LoadJSON(raw []byte) (*Catalog, error) {
	doc, err := decodeCatalog(raw)
	if err != nil {
		return nil, err
	}
	indices := make(map[route.ModelID]int)
	for i, row := range doc.Models {
		indices[row.ID] = i
	}
	for alias, id := range doc.Aliases {
		i, ok := indices[id]
		if !ok {
			return nil, fmt.Errorf("alias %q refers to unknown model %q", alias, id)
		}
		doc.Models[i].Aliases = append(doc.Models[i].Aliases, alias)
	}
	c, err := NewCatalog(doc.Models)
	if err != nil {
		return nil, err
	}
	return c, c.addCLIAliases(doc.CLIAliases)
}

func decodeCatalog(raw []byte) (catalogDocument, error) {
	var doc catalogDocument
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return doc, errors.New("model catalog must be an array or object")
	}
	var err error
	if raw[0] == '[' {
		err = decodeStrictJSON(raw, &doc.Models)
	} else {
		err = decodeStrictJSON(raw, &doc)
	}
	if err != nil {
		return doc, fmt.Errorf("model catalog: %w", err)
	}
	if doc.Schema != 0 && doc.Schema != 1 {
		return doc, fmt.Errorf("model catalog: unsupported schema %d", doc.Schema)
	}
	return doc, nil
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON content")
	}
	return nil
}

func validateMeta(row ModelMeta) error {
	if err := ValidatePlainModelID(string(row.ID)); err != nil {
		return err
	}
	if row.Family == "" || ValidatePlainModelID(row.Family) != nil {
		return fmt.Errorf("model %q: invalid family %q", row.ID, row.Family)
	}
	if slices.Contains(row.SchemaDrop, "") {
		return fmt.Errorf("model %q: empty schema_drop keyword", row.ID)
	}
	if (row.Tier != "" && !row.Tier.Valid()) || !row.Wire.Valid() {
		return fmt.Errorf("model %q: invalid tier %q or wire %q", row.ID, row.Tier, row.Wire)
	}
	if !row.Thinking.Valid() {
		return fmt.Errorf("model %q: unknown thinking mode %q", row.ID, row.Thinking)
	}
	if row.MinEffort != "" && !row.MinEffort.Valid() {
		return fmt.Errorf("model %q: unknown min_effort %q", row.ID, row.MinEffort)
	}
	if row.ContextWindow < 0 || row.MaxOutput < 0 {
		return fmt.Errorf("model %q: negative token limit", row.ID)
	}
	return nil
}

// Lookup returns an exact model, without rewriting its spelling.
func (c *Catalog) Lookup(id route.ModelID) (ModelMeta, bool) {
	if c == nil {
		return ModelMeta{}, false
	}
	row, ok := c.rows[id]
	row.Aliases, row.SchemaDrop = slices.Clone(row.Aliases), slices.Clone(row.SchemaDrop)
	return row, ok
}

// MaxOutput answers a model's output-token cap; 0 (unknown model or no fact) means no cap is applied.
func (c *Catalog) MaxOutput(id route.ModelID) int {
	row, _ := c.Lookup(id)
	return row.MaxOutput
}

// SchemaDrop answers the tool-schema keywords a model rejects; nil for an unknown model.
func (c *Catalog) SchemaDrop(id route.ModelID) []string {
	row, _ := c.Lookup(id)
	return row.SchemaDrop
}

// ContentParts says whether a model's chat reply carries content as typed parts; false for an unknown model.
func (c *Catalog) ContentParts(id route.ModelID) bool {
	row, _ := c.Lookup(id)
	return row.ContentParts
}

// TextCalls says whether a model at times writes a tool call as text; false for an unknown model.
func (c *Catalog) TextCalls(id route.ModelID) bool {
	row, _ := c.Lookup(id)
	return row.TextCalls
}

// IDs returns canonical model IDs in lexical order.
func (c *Catalog) IDs() []route.ModelID {
	var ids []route.ModelID
	if c != nil {
		for id := range c.rows {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// Resolve resolves a catalog alias; it never chooses a substitute model.
func (c *Catalog) Resolve(name string) (ModelMeta, error) {
	if err := ValidatePlainModelID(name); err != nil {
		return ModelMeta{}, err
	}
	id, ok := c.Canonical(name)
	if !ok {
		return ModelMeta{}, Unserved(route.ModelID(name), c.IDs())
	}
	row, _ := c.Lookup(id)
	return row, nil
}

// Canonical reports exact IDs and aliases, not inventory membership or fuzzy matches.
func (c *Catalog) Canonical(name string) (route.ModelID, bool) {
	if c == nil {
		return "", false
	}
	id := route.ModelID(name)
	if _, ok := c.rows[id]; ok {
		return id, true
	}
	id, ok := c.aliases[name]
	return id, ok
}

var defaultCatalog = sync.OnceValues(func() (*Catalog, error) {
	return LoadJSON(assets.ModelDefaults())
})

// DefaultCatalog returns the process-wide embedded model catalog (immutable after construction).
func DefaultCatalog() (*Catalog, error) {
	return defaultCatalog()
}

// DefaultContextWindow resolves a model's context window from the embedded catalog, handling route/display affixes.
func DefaultContextWindow(raw string) int {
	if n := defaultFact(raw, func(m ModelMeta) int { return m.ContextWindow }); n > 0 {
		return n
	}
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "[1m]") || strings.Contains(lower, "(1m context)") {
		return 1_000_000
	}
	return 0
}

// DefaultMaxOutput resolves a model's output-token cap from the embedded catalog; 0 means the catalog has none.
func DefaultMaxOutput(raw string) int {
	return defaultFact(raw, func(m ModelMeta) int { return m.MaxOutput })
}

// defaultFact strips route and display affixes from raw and returns the first positive fact its catalog row holds.
func defaultFact(raw string, fact func(ModelMeta) int) int {
	s := strings.TrimSpace(raw)
	if head, _, ok := strings.Cut(s, " · "); ok {
		s = strings.TrimSpace(head)
	}
	s = strings.TrimSpace(strings.ReplaceAll(strings.TrimSuffix(s, "[1m]"), "(1M context)", ""))
	s = strings.TrimPrefix(strings.TrimPrefix(s, "databricks-"), "system.ai.")
	cat, err := DefaultCatalog()
	if s == "" || err != nil || cat == nil {
		return 0
	}
	for _, candidate := range []string{s, strings.TrimSuffix(s, "-high")} {
		if id, ok := cat.Canonical(candidate); ok {
			if meta, ok := cat.Lookup(id); ok && fact(meta) > 0 {
				return fact(meta)
			}
		}
	}
	return 0
}
