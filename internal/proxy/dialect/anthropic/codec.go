// Package anthropic implements the Messages API wire without network access.
package anthropic

import "github.com/edotau/claude-code/internal/core/route"

// Codec implements the Anthropic Messages wire. Its zero value is usable.
type Codec struct{}

func New() *Codec               { return &Codec{} }
func (*Codec) Wire() route.Wire { return route.WireAnthropic }

const wire = route.WireAnthropic
