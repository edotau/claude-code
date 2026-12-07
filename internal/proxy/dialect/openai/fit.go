package openai

import (
	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
)

// CapTokens lowers max_completion_tokens and the legacy max_tokens above limit; a limit of 0 changes nothing.
func (*Codec) CapTokens(body []byte, limit int) ([]byte, loss.Report) {
	return shared.CapTokens(body, limit, wire, "max_completion_tokens", "max_tokens")
}

// DropSchemaKeywords removes keywords the model rejects from every tool's parameters schema.
func (*Codec) DropSchemaKeywords(body []byte, drop []string) ([]byte, loss.Report) {
	return shared.DropSchemaKeywords(body, drop, wire)
}
