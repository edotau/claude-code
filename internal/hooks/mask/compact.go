package mask

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/tools/ctxstore"
	"github.com/edotau/claude-code/internal/tools/shellwrap"
)

const (
	defaultCompactMaxLines = 80
	defaultCompactMaxBytes = 6144
	minCutBytes            = 16384
	compactHeadLines       = 30
	compactTailLines       = 25
	compactMaxDiagLines    = 25
)

// cutMode is how much of an oversized output the reducer may drop, decided by the shell rule table.
type cutMode int

const (
	cutFull cutMode = iota
	cutPassOnly
	cutNone
)

// cutModeFor keeps whole what the rule table keeps raw and what only prints files, which agents re-read when cut.
func cutModeFor(line string) cutMode {
	mode := cutFull
	steps := shellwrap.Decide(shellwrap.Call{Line: line}).Steps
	if printsFiles(steps) {
		return cutNone
	}
	for _, s := range steps {
		if s.Verdict != shellwrap.VerdictRaw || s.Reason != shellwrap.ReasonRule {
			continue
		}
		switch {
		case s.Tool == "go" && len(s.Args) > 0 && s.Args[0] == "test":
			mode = max(mode, cutPassOnly)
		case s.Tool != "rtk" || s.Rule == shellwrap.BypassRule:
			return cutNone
		}
	}
	return mode
}

// printsFiles reports a line whose every step shows file or diff text, apart from moving around and labels.
func printsFiles(steps []shellwrap.Step) bool {
	shown := false
	for _, s := range steps {
		switch s.Tool {
		case "cd", "echo", "printf":
		case "cat", "sed", "head", "tail", "nl", "awk":
			shown = true
		case "git":
			if len(s.Args) == 0 || (s.Args[0] != "show" && s.Args[0] != "diff") {
				return false
			}
			shown = true
		default:
			return false
		}
	}
	return shown
}

// compactVerboseOutput trims oversized repetitive Bash output without disk spill, for in-memory benchmarks.
func compactVerboseOutput(in event.HookInput, out any, maxLines, maxBytes int) (any, bool) {
	return compactVerboseOutputWithSpill(context.Background(), "", in, out, maxLines, maxBytes)
}

// compactVerboseOutputWithSpill trims oversized repetitive Bash output and indexes full scrubbed text in ctxstore.
func compactVerboseOutputWithSpill(
	ctx context.Context, stateDir string, in event.HookInput, out any, maxLines, maxBytes int,
) (any, bool) {
	if (in.Event != "" && in.Event != event.PostToolUse) || !in.IsBash() || out == nil {
		return out, false
	}
	cmd, _ := in.ToolCommand()
	c := compactor{mode: cutModeFor(cmd), maxLines: cmp.Or(max(maxLines, 0), defaultCompactMaxLines),
		maxBytes: cmp.Or(max(maxBytes, 0), defaultCompactMaxBytes),
		cutBytes: cmp.Or(max(maxBytes, 0), minCutBytes)}
	if c.mode == cutNone {
		return out, false
	}
	if strings.TrimSpace(stateDir) != "" {
		c.spill = func(raw string, keptBytes int) string {
			return spillCompactedOutput(ctx, stateDir, in, raw, keptBytes)
		}
	}
	switch v := out.(type) {
	case string:
		return c.text(v)
	case []byte:
		compacted, changed := c.text(string(v))
		if !changed {
			return out, false
		}
		return compacted, true
	case map[string]any:
		return c.fields(v)
	default:
		return out, false
	}
}

// compactor is one output's trim settings; a nil spill trims without a stored copy (benchmarks only).
type compactor struct {
	mode     cutMode
	maxLines int
	maxBytes int
	cutBytes int
	spill    func(raw string, keptBytes int) string
}

func (c compactor) fields(in map[string]any) (map[string]any, bool) {
	var cloned map[string]any
	for _, key := range []string{"stdout", "stderr", "output", "content"} {
		text, ok := in[key].(string)
		if !ok || text == "" {
			continue
		}
		compacted, changed := c.text(text)
		if !changed {
			continue
		}
		if cloned == nil {
			cloned = maps.Clone(in)
		}
		cloned[key] = compacted
		if key == "output" {
			syncContentTextParts(cloned, text, compacted)
		}
	}
	if cloned == nil {
		return in, false
	}
	return cloned, true
}

// text trims one output; when the full text cannot be stored it returns the output whole, so nothing is lost.
func (c compactor) text(text string) (string, bool) {
	head, note, tail, ok := c.plan(text)
	if !ok {
		return text, false
	}
	if c.spill != nil {
		path := c.spill(text, joinedLen(head)+joinedLen(tail))
		if path == "" {
			return text, false
		}
		note += fmt.Sprintf("; full output indexed at %s — query with ctx_search", path)
	}
	res := joinCompacted(head, note, tail)
	if len(res) >= len(text) {
		return text, false
	}
	return res, true
}

func joinCompacted(head []string, note string, tail []string) string {
	var b strings.Builder
	b.Grow(joinedLen(head) + len(note) + 3 + joinedLen(tail))
	first := true
	write := func(s string) {
		if !first {
			b.WriteByte('\n')
		}
		first = false
		b.WriteString(s)
	}
	for _, line := range head {
		write(line)
	}
	write(note)
	b.WriteByte(']')
	for _, line := range tail {
		write(line)
	}
	return b.String()
}

// plan picks the kept lines before and after the reducer note; the note is left open for the spill pointer.
func (c compactor) plan(text string) (head []string, note string, tail []string, ok bool) {
	if len(text) <= c.maxBytes && strings.Count(text, "\n")+1 <= c.maxLines {
		return nil, "", nil, false
	}
	filtered, droppedPass := dropPassingNoise(text)
	if c.mode == cutPassOnly || joinedLen(filtered) <= c.cutBytes {
		note = fmt.Sprintf("[reducers: compacted %d passing test/progress lines (%d -> %d bytes)",
			droppedPass, len(text), joinedLen(filtered))
		return filtered, note, nil, droppedPass > 0
	}
	headN := min(compactHeadLines, len(filtered))
	tailStart := max(headN, len(filtered)-compactTailLines)
	diags := collectDiagnosticLines(filtered[headN:tailStart], compactMaxDiagLines)
	omitted := (tailStart - headN) - len(diags) + droppedPass
	note = fmt.Sprintf("[reducers: compacted %d middle/passing lines (%d bytes total)", omitted, len(text))
	return filtered[:headN], note, slices.Concat(diags, filtered[tailStart:]), omitted > 0
}

func spillCompactedOutput(ctx context.Context, stateDir string, in event.HookInput, raw string, keptBytes int) string {
	if strings.TrimSpace(stateDir) == "" || raw == "" {
		return ""
	}
	sctx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	st, err := ctxstore.Open(sctx, ctxstore.Options{StateDir: stateDir, Workdir: in.CWD})
	if err != nil {
		return ""
	}
	defer func() { _ = st.Close() }()
	cmd, _ := in.ToolCommand()
	sourceID := fmt.Sprintf("spill:bash-%d", time.Now().UnixMilli())
	idx, err := st.Index(sctx, memo.CtxIndexRequest{
		Schema: memo.CtxSchema, SessionID: in.SessionID, Worktree: in.CWD, Agent: in.AgentName,
		Kind: "spill", Label: firstLineLabel(cmd), Path: sourceID, Content: raw,
	})
	if err != nil {
		return ""
	}
	_ = st.RecordEvent(sctx, memo.CtxEvent{
		SessionID: in.SessionID, Worktree: in.CWD, Agent: in.AgentName,
		Kind: "spill", Tool: in.ToolName, Path: idx.Path, OK: true,
		RawBytes: len(raw), ReturnedBytes: keptBytes,
	})
	return idx.Path
}

func firstLineLabel(cmd string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(cmd), "\n")
	if len(line) > 80 {
		return line[:80]
	}
	if line == "" {
		return "bash output"
	}
	return line
}

// dropPassingNoise keeps the lines of text that are not passing-test progress, and counts the ones it drops.
func dropPassingNoise(text string) ([]string, int) {
	left := strings.Count(text, "\n") + 1
	kept := make([]string, 0, min(left, 64))
	dropped := 0
	for more := true; more; left-- {
		var line string
		line, text, more = strings.Cut(text, "\n")
		if isPassingNoise(strings.TrimSpace(line)) {
			dropped++
			continue
		}
		if len(kept) == cap(kept) {
			kept = slices.Grow(kept, left)
		}
		kept = append(kept, line)
	}
	return kept, dropped
}

func isPassingNoise(trim string) bool {
	return strings.HasPrefix(trim, "=== RUN ") || strings.HasPrefix(trim, "=== PAUSE ") ||
		strings.HasPrefix(trim, "=== CONT ") || strings.HasPrefix(trim, "--- PASS:")
}

func collectDiagnosticLines(middle []string, limit int) []string {
	var out []string
	for _, line := range middle {
		if containsASCIIFold(line, "fail") ||
			containsASCIIFold(line, "error") ||
			containsASCIIFold(line, "panic") ||
			containsASCIIFold(line, "fatal") ||
			containsASCIIFold(line, "warn") {
			out = append(out, line)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

// Diagnostic keywords are lowercase ASCII, so folding bytes avoids allocating a lowercase copy of each output line.
func containsASCIIFold(text, lower string) bool {
	for i := 0; i <= len(text)-len(lower); i++ {
		j := 0
		for j < len(lower) {
			c := text[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lower[j] {
				break
			}
			j++
		}
		if j == len(lower) {
			return true
		}
	}
	return false
}

func joinedLen(lines []string) int {
	total := max(0, len(lines)-1)
	for _, l := range lines {
		total += len(l)
	}
	return total
}
