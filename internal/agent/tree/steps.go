// steps.go reads a subagent transcript into the task panel's steps and final result.

package tree

import (
	"encoding/json"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/platform/textutil"
)

const (
	stepLimit     = 100  // newest steps kept per subagent
	stepTextMax   = 2000 // runes of one step's text
	stepResultMax = 8000 // runes of the final result
	handbackTool  = "SubagentHandback"
)

// Step is one transcript event of a subagent: a tool call, a text block or the hand-back result.
type Step struct {
	Kind  string    `json:"kind"` // tool|text|result
	Tool  string    `json:"tool,omitempty"`
	Arg   string    `json:"arg,omitempty"`
	Text  string    `json:"text,omitempty"`
	At    time.Time `json:"at"`
	Error bool      `json:"error,omitempty"` // the tool call's result came back as an error
}

// stepLine is the transcript record subset the steps read.
type stepLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Message   struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// attachSteps fills Steps and Result on every subagent of the scoped sessions, workflow agents included.
func attachSteps(tree *Tree) {
	for i := range tree.Sessions {
		s := &tree.Sessions[i]
		for j := range s.Subagents {
			fillSteps(&s.Subagents[j])
		}
		for _, run := range s.Workflows {
			for _, phase := range run.Phases {
				for k := range phase.Agents {
					fillSteps(&phase.Agents[k])
				}
			}
		}
	}
}

// fillSteps reads sub's whole transcript once; an unreadable one leaves both fields empty.
func fillSteps(sub *Subagent) {
	f, err := os.Open(sub.Transcript)
	if err != nil {
		return
	}
	defer f.Close() // read-only handle: a close error loses nothing
	var steps []Step
	index := map[string]int{} // tool_use id -> its step, to flag an error result
	_, _ = textutil.ScanRawLines(f, true, func(line []byte) {
		steps = foldStep(steps, index, line, &sub.Result)
	})
	sub.Steps = steps[max(len(steps)-stepLimit, 0):]
}

// foldStep appends one record's steps; index positions stay valid because steps only grow until the final cut.
func foldStep(steps []Step, index map[string]int, line []byte, result *string) []Step {
	var rec stepLine
	if json.Unmarshal(line, &rec) != nil || (rec.Type != "assistant" && rec.Type != "user") {
		return steps
	}
	var blocks []transcriptBlock
	if json.Unmarshal(rec.Message.Content, &blocks) != nil {
		return steps
	}
	at := parseRFC3339(rec.Timestamp)
	for _, b := range blocks {
		if rec.Type == "user" {
			flagError(steps, index, b)
		} else if st, ok := assistantStep(b, at, result); ok {
			if st.Kind == "tool" {
				index[b.ID] = len(steps)
			}
			steps = append(steps, st)
		}
	}
	return steps
}

// flagError marks the tool step a failed tool_result answers.
func flagError(steps []Step, index map[string]int, b transcriptBlock) {
	if i, ok := index[b.ToolUseID]; ok && b.Type == "tool_result" && b.IsError {
		steps[i].Error = true
	}
}

// assistantStep is the step an assistant block shows; a hand-back also sets result.
func assistantStep(b transcriptBlock, at time.Time, result *string) (Step, bool) {
	switch {
	case b.Type == "text" && b.Text != "":
		return Step{Kind: "text", Text: clipStep(b.Text, stepTextMax), At: at}, true
	case b.Type == "tool_use" && b.Name == handbackTool:
		msg := handbackMessage(b.Input)
		*result = clipStep(msg, stepResultMax)
		return Step{Kind: "result", Tool: b.Name, Text: clipStep(msg, stepTextMax), At: at}, true
	case b.Type == "tool_use":
		return Step{Kind: "tool", Tool: b.Name, Arg: toolArg(b.Input), At: at}, true
	}
	return Step{}, false
}

func handbackMessage(input json.RawMessage) string {
	var in struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(input, &in) // a malformed input leaves the message empty
	return in.Message
}

// clipStep redacts secrets and cuts s to max runes, keeping its line breaks.
func clipStep(s string, limit int) string {
	return textutil.CapRunes(textutil.RedactSecrets(s), limit, "…")
}
