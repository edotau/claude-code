package dialect

import (
	"fmt"
	"sync"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/anthropic"
	"github.com/edotau/claude-code/internal/proxy/dialect/gemini"
	"github.com/edotau/claude-code/internal/proxy/dialect/openai"
	"github.com/edotau/claude-code/internal/proxy/dialect/responses"
)

// Registry is a concurrency-safe, explicitly constructed codec set. Its zero value is usable.
type Registry struct {
	mu     sync.RWMutex
	codecs map[route.Wire]Codec
}

// DefaultRegistry creates a fresh registry; invocations is not a conversational wire codec.
func DefaultRegistry() *Registry {
	r := &Registry{}
	for _, c := range []Codec{anthropic.New(), openai.New(), responses.New(), gemini.New()} {
		r.Register(c)
	}
	return r
}

// Register installs or replaces a codec. Nil codecs are ignored.
func (r *Registry) Register(c Codec) {
	if c == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.codecs == nil {
		r.codecs = make(map[route.Wire]Codec)
	}
	r.codecs[c.Wire()] = c
}

// For returns a codec or an explicit unsupported-wire error.
func (r *Registry) For(wire route.Wire) (Codec, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if c, ok := r.codecs[wire]; ok {
		return c, nil
	}
	return nil, fmt.Errorf("no codec for wire %q", wire)
}
