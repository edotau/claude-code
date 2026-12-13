package remember

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/instruction"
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
	if err == nil && n == 0 && h.opts.Jev != nil {
		n, err = h.captureSemantic(ctx, in)
	}
	var msgs []string
	if n > 0 {
		msgs = append(msgs, fmt.Sprintf("memory: captured %d tagged learnings for reflection", n))
	}
	if in.Event == event.PreCompact { // the context is about to be cut: leave the session a handoff to resume from
		path, hoErr := h.writeHandoff(ctx, in)
		err = errors.Join(err, hoErr)
		if path != "" {
			msgs = append(msgs, "memory: handoff written to "+path)
			err = errors.Join(err, h.clearRecall(in.SessionID))
		}
	}
	if in.Event == event.Stop {
		if root, _ := repoOf(in.CWD); root != "" {
			h.triggerGraphSync(ctx, root)
		}
		msg, medErr := h.meditate(ctx, in)
		err = errors.Join(err, medErr)
		if msg != "" {
			msgs = append(msgs, msg)
		}
	}
	return notify(strings.Join(msgs, "; ")), err
}

// captureSemantic asks Jev whether the turn holds a lasting fact. On Stop the call goes to a detached process when
// one is wired: the reply does not depend on the answer, and the model's half second would hold every stop.
func (h *handler) captureSemantic(ctx context.Context, in event.HookInput) (int, error) {
	if in.Event == event.Stop && h.opts.DetachCapture != nil && h.opts.DetachCapture(in) == nil {
		return 0, nil
	}
	return captureWithJev(ctx, h, in)
}

// CaptureDetached runs the semantic capture for one Stop payload outside the hook, with time for a busy model.
func CaptureDetached(ctx context.Context, opts Options, in event.HookInput) (int, error) {
	if dir := strings.TrimSpace(opts.StateDir); opts.Jev == nil && dir != "" {
		opts.Jev = openRememberJev(dir, detachedJevTimeout)
	}
	h, ok := New(opts).(*handler)
	if !ok || h.opts.Jev == nil {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, detachedJevTimeout)
	defer cancel()
	return captureWithJev(ctx, h, in)
}

// clearRecall resets both windows only after a handoff exists because compaction discards the offered context.
func (h *handler) clearRecall(session string) error {
	if session == "" {
		return nil
	}
	err := os.Remove(h.seenFile(session))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return errors.Join(err, instruction.ClearSeen(h.opts.StateDir, session))
}

// capture scans recent assistant text for DECISION/BUG/NEXT/NOTE lines and appends the new ones.
func (h *handler) capture(in event.HookInput) (int, error) {
	texts := assistantTexts(in.TranscriptPath, in.Event == event.Stop)
	if last := in.LastAssistantMessage; last != "" {
		texts = append(texts, last)
	}
	file := h.memState(candidatesFile)
	known := fsx.Tail(file, candidatesTail)
	base := h.newLearningBase(in)
	added := 0
	for _, text := range texts {
		for _, m := range tagLine.FindAllStringSubmatch(text, -1) {
			row := h.candidate(base, m[1], m[2])
			nextKnown, ok, err := h.appendCandidate(file, known, row)
			if err != nil {
				return added, err
			}
			if ok {
				known = nextKnown
				added++
			}
		}
	}
	return added, nil
}

// newLearningBase builds shared metadata for one candidates.jsonl entry.
func (h *handler) newLearningBase(in event.HookInput) learning {
	_, repo := repoOf(in.CWD)
	now := time.Now
	if h.opts.Now != nil {
		now = h.opts.Now
	}
	return learning{
		At:      now().UTC().Format("2006-01-02T15:04:05Z"),
		Event:   string(in.Event),
		Session: in.SessionID,
		Repo:    repo,
	}
}

// appendCandidate deduplicates row by content hash and appends it to candidates.jsonl with 0600 permissions.
func (h *handler) appendCandidate(file, known string, row learning) (string, bool, error) {
	if len(row.Text) < 3 || strings.Contains(known, `"hash":"`+row.Hash+`"`) {
		return known, false, nil
	}
	line, err := json.Marshal(row)
	if err != nil {
		return known, false, err
	}
	if err := appendPrivate(file, line); err != nil {
		return known, false, err
	}
	return known + string(line), true, nil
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
	for raw := range strings.SplitSeq(fsx.Tail(path, transcriptTail), "\n") {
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
