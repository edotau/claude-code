// Package openai implements the Chat Completions wire without network access.
package openai

import "github.com/edotau/claude-code/internal/core/route"

type Codec struct{}

func New() *Codec               { return &Codec{} }
func (*Codec) Wire() route.Wire { return route.WireOpenAI }

const wire = route.WireOpenAI
