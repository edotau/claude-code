package hold

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"time"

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

// Copilot writes its transcript about 100 ms after it calls the hook, so an absent reply is read again until replyWait.
const (
	replyWait = time.Second
	replyPoll = 50 * time.Millisecond
)

// finalReply is the message the turn ended on, from the payload or, where an agent leaves it out, its transcript.
func finalReply(ctx context.Context, in event.HookInput) string {
	if in.LastAssistantMessage != "" || in.TranscriptPath == "" {
		return in.LastAssistantMessage
	}
	ctx, cancel := context.WithTimeout(ctx, replyWait)
	defer cancel()
	for {
		if text := lastReply(fsx.Tail(in.TranscriptPath, replyTail)); text != "" {
			return text
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(replyPoll):
		}
	}
}

// lastReply is the newest reply in a transcript's tail; a turn that started after it has not been answered yet.
func lastReply(tail string) string {
	last := ""
	for line := range strings.SplitSeq(tail, "\n") {
		var row transcriptReply
		if json.Unmarshal([]byte(line), &row) != nil {
			continue
		}
		switch row.Type {
		case "assistant.turn_start", "SYSTEM_MESSAGE", "USER_INPUT":
			last = ""
		case "assistant.message":
			last = cmp.Or(row.Data.Content, last)
		case "PLANNER_RESPONSE":
			last = cmp.Or(row.Content, last)
		}
	}
	return last
}
