package event

import "github.com/edotau/claude-code/internal/core/orch"

// StreamSchema is the current dispatch --format stream-json NDJSON envelope version.
const StreamSchema = 1

// StreamEnvelope is one public NDJSON line for mods/; consumers use it instead of reading internal state files.
type StreamEnvelope struct {
	Schema         int            `json:"schema"`
	Trace          orch.Trace     `json:"trace"`
	orch.StreamMsg                // fields flattened beside schema and trace; raw agent bytes are excluded
	Result         *orch.Envelope `json:"result,omitempty"` // terminal dispatch envelope
}
