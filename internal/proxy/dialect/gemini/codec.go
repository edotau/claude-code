// Package gemini implements generateContent and SSE streamGenerateContent bodies.
package gemini

import "github.com/edotau/claude-code/internal/core/route"

type Codec struct{}

func New() *Codec               { return &Codec{} }
func (*Codec) Wire() route.Wire { return route.WireGemini }

const wire = route.WireGemini
