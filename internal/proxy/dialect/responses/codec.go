// Package responses implements the OpenAI Responses wire without network access.
package responses

import "github.com/edotau/claude-code/internal/core/route"

type Codec struct{}

func New() *Codec               { return &Codec{} }
func (*Codec) Wire() route.Wire { return route.WireResponses }

const wire = route.WireResponses
