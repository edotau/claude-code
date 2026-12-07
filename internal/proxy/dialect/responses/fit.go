package responses

import (
	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
)

// CapTokens lowers max_output_tokens above limit; a limit of 0 changes nothing.
func (*Codec) CapTokens(body []byte, limit int) ([]byte, loss.Report) {
	return shared.CapTokens(body, limit, wire, "max_output_tokens")
}
