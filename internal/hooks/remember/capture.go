package remember

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Capture bounds: transcript and candidates tails read, and the longest learning kept.
const (
	transcriptTail = 256 << 10
	candidatesTail = 64 << 10
	maxLearning    = 500
	candidatesFile = "candidates.jsonl"
)

// tagLine matches a tagged learning at the start of a line, allowing list markers and bold around the tag.
var tagLine = regexp.MustCompile(`(?m)^[\t ]*(?:[-*>][\t ]*)*(?:\*\*|__)?(DECISION|BUG|NEXT|NOTE)` +
	`(?:\*\*|__)?:(?:\*\*|__)?[\t ]*(.+)$`)

// learning is one candidates.jsonl row awaiting reflection.
type learning struct {
	At      string `json:"at"`
	Event   string `json:"event"`
	Session string `json:"session_id,omitempty"`
	Repo    string `json:"repo,omitempty"`
	Tag     string `json:"tag"`
	Text    string `json:"text"`
	Hash    string `json:"hash"`
}

// transcriptLine is the part of one transcript JSONL row capture reads.
type transcriptLine struct {
	Type    string `json:"type"`
	Message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// onCapture appends tagged learnings to candidates.jsonl; PreCompact also writes a handoff, Stop may meditate.
func (h *handler) onCapture(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	n, err := h.capture(in)
	var msgs []string
	if n > 0 {
		msgs = append(msgs, fmt.Sprintf("memory: captured %d tagged learnings for reflection", n))
	}
	if in.Event == event.PreCompact { // the context is about to be cut: leave the session a handoff to resume from
		path, hoErr := h.writeHandoff(ctx, in)
		err = errors.Join(err, hoErr)
		if path != "" {
			msgs = append(msgs, "memory: handoff written to "+path)
		}
	}
	if in.Event == event.Stop {
		msg, medErr := h.meditate(ctx, in)
		err = errors.Join(err, medErr)
		if msg != "" {
			msgs = append(msgs, msg)
		}
	}
	return notify(strings.Join(msgs, "; ")), err
}

// capture scans recent assistant text for DECISION/BUG/NEXT/NOTE lines and appends the new ones.
func (h *handler) capture(in event.HookInput) (int, error) {
	texts := assistantTexts(in.TranscriptPath, in.Event == event.Stop)
	if last := lastAssistant(in.Raw); last != "" {
		texts = append(texts, last)
	}
	_, repo := repoOf(in.CWD)
	file := h.memState(candidatesFile)
	known := tailText(file, candidatesTail)
	base := learning{At: h.opts.Now().UTC().Format("2006-01-02T15:04:05Z"), Event: string(in.Event),
		Session: in.SessionID, Repo: repo}
	added := 0
	for _, text := range texts {
		for _, m := range tagLine.FindAllStringSubmatch(text, -1) {
			row := h.candidate(base, m[1], m[2])
			if len(row.Text) < 3 || strings.Contains(known, `"hash":"`+row.Hash+`"`) {
				continue
			}
			line, err := json.Marshal(row)
			if err != nil {
				return added, err
			}
			if err := appendPrivate(file, line); err != nil {
				return added, err
			}
			known += string(line)
			added++
		}
	}
	return added, nil
}

// candidate builds one row; scrubbing precedes truncation and hashing so no raw secret reaches disk or the hash.
func (h *handler) candidate(base learning, tag, raw string) learning {
	text := h.opts.Scrubber.String(strings.TrimSpace(strings.Trim(raw, "* \t")))
	base.Tag = tag
	base.Text = textx.Truncate(text, maxLearning)
	base.Hash = fsx.SHA256Bytes([]byte(base.Tag + "\x00" + base.Text))[:16]
	return base
}

// appendPrivate appends one line at 0600 and tightens a file created earlier with wider permissions.
func appendPrivate(file string, line []byte) error {
	if err := fsx.AppendLine(file, line, 0o600); err != nil {
		return err
	}
	return os.Chmod(file, 0o600)
}

// assistantTexts returns assistant text from the transcript tail; lastTurn keeps only text after the last user prompt.
func assistantTexts(path string, lastTurn bool) []string {
	if path == "" {
		return nil
	}
	var out []string
	for raw := range strings.SplitSeq(tailText(path, transcriptTail), "\n") {
		var row transcriptLine
		if json.Unmarshal([]byte(raw), &row) != nil {
			continue
		}
		role := row.Message.Role
		if role == "" {
			role = row.Type
		}
		text := contentText(row.Message.Content)
		switch {
		case role == "user" && lastTurn && text != "":
			out = out[:0]
		case role == "assistant" && text != "":
			out = append(out, text)
		}
	}
	return out
}

// contentText joins the text of a message content that is either a string or a list of typed blocks.
func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// lastAssistant reads the final reply some agents put on the Stop payload itself.
func lastAssistant(raw []byte) string {
	var fields map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	for _, key := range []string{"last_assistant_message", "lastAssistantMessage"} {
		if s, ok := fields[key].(string); ok {
			return s
		}
	}
	return ""
}

// tailText reads at most limit trailing bytes of a file, dropping a cut first line; a missing file reads as "".
func tailText(path string, limit int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	offset := max(0, info.Size()-limit)
	buf, err := io.ReadAll(io.NewSectionReader(f, offset, info.Size()-offset))
	if err != nil {
		return ""
	}
	text := string(buf)
	if offset > 0 {
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
	}
	return text
}
