package hold

import (
	"encoding/json"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// replyTail is how much of a transcript's end is searched for the final reply.
const replyTail = 256 << 10

// transcriptReply is a transcript line that carries a reply: Copilot's assistant.message or Antigravity's response.
type transcriptReply struct {
	Type    string `json:"type"`
	Content string `json:"content"`
	Data    struct {
		Content string `json:"content"`
	} `json:"data"`
}

// finalReply is the message the turn ended on, from the payload or, where an agent leaves it out, its transcript.
func finalReply(in event.HookInput) string {
	if in.LastAssistantMessage != "" || in.TranscriptPath == "" {
		return in.LastAssistantMessage
	}
	last := ""
	for line := range strings.SplitSeq(fsx.Tail(in.TranscriptPath, replyTail), "\n") {
		if !strings.Contains(line, `"assistant.message"`) && !strings.Contains(line, `"PLANNER_RESPONSE"`) {
			continue
		}
		var row transcriptReply
		if json.Unmarshal([]byte(line), &row) != nil {
			continue
		}
		switch {
		case row.Type == "assistant.message" && row.Data.Content != "":
			last = row.Data.Content
		case row.Type == "PLANNER_RESPONSE" && row.Content != "":
			last = row.Content
		}
	}
	return last
}
