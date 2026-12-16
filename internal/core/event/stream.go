package event

import "github.com/edotau/claude-code/internal/core/subagents"

// StreamSchema is the current dispatch --format stream-json NDJSON envelope version.
const StreamSchema = 1

// StreamEnvelope is one public NDJSON line for mods/; StreamMsg is flattened in without raw agent bytes.
type StreamEnvelope struct {
	Schema int             `json:"schema"`
	Trace  subagents.Trace `json:"trace"`
	subagents.StreamMsg
	Result *subagents.Envelope `json:"result,omitempty"`
}
