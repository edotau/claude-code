// Package configure edits vault overlays and maintains existing settings without interactive or ambient configuration.
package configure

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/observe/price"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/table"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/toolset"
	"go.yaml.in/yaml/v4"
)

// Kind names the same documents that downstream loaders read from the vault.
type Kind string

const (
	Providers    Kind = "providers"
	Capabilities Kind = "capabilities"
	Routing      Kind = "routing"
	Models       Kind = "models"
	Prices       Kind = "prices"
)

// Options supplies the base catalog needed to resolve capability toggles against existing defaults.
type Options struct {
	Capabilities []capability.Capability
}

// Editor borrows its store; the caller owns its lifetime and serializes edits to shared settings paths.
type Editor struct {
	store    *vault.Store
	defaults []capability.Capability
}

func New(store *vault.Store, opts Options) (*Editor, error) {
	if store == nil {
		return nil, errors.New("configure: vault is required")
	}
	base, err := toolset.Load(opts.Capabilities, nil)
	if err != nil {
		return nil, err
	}
	return &Editor{store: store, defaults: base.Items}, nil
}

// RenderOverlay returns only the stored override, never merged defaults that could become accidental overrides.
func (e *Editor) RenderOverlay(kind Kind) ([]byte, bool, error) {
	if !supported(kind) {
		return nil, false, fmt.Errorf("configure: unsupported overlay %q", kind)
	}
	raw, found, err := e.store.GetOverlay(string(kind))
	if err != nil || !found {
		return nil, found, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, true, errors.New("configure: invalid stored JSON")
	}
	blockStyle(&doc)
	out, err := yaml.Marshal(&doc)
	return out, true, err
}

func blockStyle(node *yaml.Node) {
	node.Style = 0
	for _, child := range node.Content {
		blockStyle(child)
	}
}

// StoreOverlay validates before its sole write; failed edits leave the stored document untouched.
func (e *Editor) StoreOverlay(kind Kind, text []byte) (bool, error) {
	if !supported(kind) {
		return false, fmt.Errorf("configure: unsupported overlay %q", kind)
	}
	node, err := parseYAML(text)
	if err != nil {
		return false, err
	}
	raw, err := overlayJSON(kind, node)
	if err != nil {
		return false, err
	}
	if err := e.validate(kind, raw); err != nil {
		return false, err
	}
	previous, _, err := e.store.GetOverlay(string(kind))
	if err != nil {
		return false, err
	}
	if bytes.Equal(previous, raw) {
		return false, nil
	}
	if err := e.store.SetOverlay(string(kind), raw); err != nil {
		return false, err
	}
	return true, nil
}

func supported(kind Kind) bool {
	return kind == Providers || kind == Capabilities || kind == Routing || kind == Models || kind == Prices
}

func (e *Editor) validate(kind Kind, raw json.RawMessage) error {
	var err error
	switch kind {
	case Providers:
		_, err = registry.Load(nil, raw)
	case Capabilities:
		_, err = toolset.Load(e.defaults, raw)
	case Routing:
		_, err = table.LoadJSON(raw)
	case Models:
		_, err = models.LoadJSON(raw)
	case Prices:
		_, err = price.LoadJSON(raw)
	}
	if err != nil {
		return fmt.Errorf("configure: %s: %w", kind, err)
	}
	return nil
}
