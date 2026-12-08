package vendorcfg

import (
	"errors"
	"fmt"
	"slices"

	"github.com/edotau/claude-code/internal/core/loss"
)

// Registry maps vendor names to codecs; it is built by explicit calls, never by package init.
type Registry struct {
	codecs map[string]Codec
	names  []string // registration order
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{codecs: map[string]Codec{}}
}

// DefaultRegistry returns a registry holding all built-in vendor codecs.
func DefaultRegistry() *Registry {
	r := NewRegistry()
	codecs := []Codec{
		NewClaude(), NewCodex(), NewCopilot(), NewGemini(), NewOpencode(), NewPi(),
		NewAntigravity(), NewCursor(), NewClaudeDesktop(), NewVSCode(),
	}
	for _, c := range codecs {
		r.codecs[c.Name()] = c
		r.names = append(r.names, c.Name())
	}
	return r
}

// Register adds a codec; a second codec with the same name is refused.
func (r *Registry) Register(c Codec) error {
	if c == nil || c.Name() == "" {
		return errors.New("vendorcfg: codec needs a name")
	}
	if _, taken := r.codecs[c.Name()]; taken {
		return fmt.Errorf("vendorcfg: codec %q already registered", c.Name())
	}
	r.codecs[c.Name()] = c
	r.names = append(r.names, c.Name())
	return nil
}

// Lookup returns the codec for the vendor.
func (r *Registry) Lookup(name string) (Codec, bool) {
	c, ok := r.codecs[name]
	return c, ok
}

// Names lists the registered vendors in registration order.
func (r *Registry) Names() []string {
	return slices.Clone(r.names)
}

// Convert decodes raw with from and splices it into existing with to; Extra survives only when from == to.
func (r *Registry) Convert(from, to string, raw, existing []byte) ([]byte, loss.Report, error) {
	src, ok := r.Lookup(from)
	if !ok {
		return nil, loss.Report{}, fmt.Errorf("vendorcfg: no codec %q", from)
	}
	dst, ok := r.Lookup(to)
	if !ok {
		return nil, loss.Report{}, fmt.Errorf("vendorcfg: no codec %q", to)
	}
	cfg, decoded, err := src.Decode(raw)
	if err != nil {
		return nil, loss.Report{}, err
	}
	out, encoded, err := dst.Encode(cfg, existing)
	if err != nil {
		return nil, loss.Report{}, err
	}
	return out, decoded.With(encoded.Items...), nil
}
