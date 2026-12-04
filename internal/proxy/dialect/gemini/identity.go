package gemini

import (
	"fmt"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

// callIDs correlates Gemini's optional IDs by ordered function name when the source omitted IDs.
type callIDs struct {
	next    int
	pending map[string][]string
}

func (ids *callIDs) assign(parts []msg.ContentPart, rep *loss.Report) {
	if ids.pending == nil {
		ids.pending = map[string][]string{}
	}
	for i := range parts {
		p := &parts[i]
		switch p.Kind {
		case msg.PartToolCall:
			if p.ToolCallID == "" {
				p.ToolCallID = fmt.Sprintf("call_%d", ids.next)
				ids.next++
				shared.Note(rep, wire, "functionCall.id", loss.Degraded, "missing call ID synthesized from conversation order")
			}
			ids.pending[p.ToolName] = append(ids.pending[p.ToolName], p.ToolCallID)
		case msg.PartToolResult:
			ids.result(p, rep)
		}
	}
}

func (ids *callIDs) result(p *msg.ContentPart, rep *loss.Report) {
	pending := ids.pending[p.ToolName]
	if p.ToolCallID == "" && len(pending) > 0 {
		p.ToolCallID = pending[0]
		ids.pending[p.ToolName] = pending[1:]
		return
	}
	for i, id := range pending {
		if id == p.ToolCallID {
			ids.pending[p.ToolName] = append(pending[:i], pending[i+1:]...)
			return
		}
	}
	if p.ToolCallID == "" {
		shared.Note(rep, wire, "functionResponse.id", loss.Unsupported, "result has no matching preceding call")
	}
}
