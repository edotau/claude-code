package mask

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/tools/ctxstore"
)

const (
	defaultCompactMaxLines = 80
	defaultCompactMaxBytes = 6144
	compactHeadLines       = 30
	compactTailLines       = 25
	compactMaxDiagLines    = 25
)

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
	if maxLines <= 0 {
		maxLines = defaultCompactMaxLines
	}
	if maxBytes <= 0 {
		maxBytes = defaultCompactMaxBytes
	}
	spill := func(raw string, keptBytes int) string {
		return spillCompactedOutput(ctx, stateDir, in, raw, keptBytes)
	}
	switch v := out.(type) {
	case string:
		return compactTextWithSpill(v, maxLines, maxBytes, spill)
	case []byte:
		compacted, changed := compactTextWithSpill(string(v), maxLines, maxBytes, spill)
		if !changed {
			return out, false
		}
		return compacted, true
	case map[string]any:
		return compactMapWithSpill(v, maxLines, maxBytes, spill)
	default:
		return out, false
	}
}

func compactMapWithSpill(
	in map[string]any, maxLines, maxBytes int, spill func(raw string, keptBytes int) string,
) (map[string]any, bool) {
	var cloned map[string]any
	for _, key := range []string{"stdout", "stderr", "output", "content"} {
		text, ok := in[key].(string)
		if !ok || text == "" {
			continue
		}
		compacted, changed := compactTextWithSpill(text, maxLines, maxBytes, spill)
		if !changed {
			continue
		}
		if cloned == nil {
			cloned = maps.Clone(in)
		}
		cloned[key] = compacted
	}
	if cloned == nil {
		return in, false
	}
	return cloned, true
}

func compactText(text string, maxLines, maxBytes int) (string, bool) {
	return compactTextWithSpill(text, maxLines, maxBytes, nil)
}

func compactTextWithSpill(
	text string, maxLines, maxBytes int, spill func(raw string, keptBytes int) string,
) (string, bool) {
	lines := strings.Split(text, "\n")
	if len(lines) <= maxLines && len(text) <= maxBytes {
		return text, false
	}
	filtered, droppedPass := dropPassingNoise(lines)
	if len(filtered) <= maxLines && joinedLen(filtered) <= maxBytes {
		res := strings.Join(filtered, "\n")
		suffix := spillSuffix(spill, text, len(res))
		note := fmt.Sprintf("[reducers: compacted %d passing test/progress lines (%d -> %d bytes)%s]",
			droppedPass, len(text), len(res), suffix)
		return res + "\n" + note, true
	}
	headN := min(compactHeadLines, len(filtered))
	tailStart := max(headN, len(filtered)-compactTailLines)
	diags := collectDiagnosticLines(filtered[headN:tailStart], compactMaxDiagLines)
	omitted := (tailStart - headN) - len(diags) + droppedPass
	out := make([]string, 0, headN+len(diags)+(len(filtered)-tailStart)+2)
	out = append(out, filtered[:headN]...)
	keptEst := joinedLen(filtered[:headN]) + joinedLen(diags) + joinedLen(filtered[tailStart:])
	if omitted > 0 {
		suffix := spillSuffix(spill, text, keptEst)
		out = append(out, fmt.Sprintf("[reducers: compacted %d middle/passing lines (%d bytes total)%s]",
			omitted, len(text), suffix))
	}
	out = append(out, diags...)
	out = append(out, filtered[tailStart:]...)
	res := strings.Join(out, "\n")
	if len(res) >= len(text) {
		return text, false
	}
	return res, true
}

func spillSuffix(spill func(raw string, keptBytes int) string, raw string, keptBytes int) string {
	if spill == nil {
		return ""
	}
	path := spill(raw, keptBytes)
	if path == "" {
		return ""
	}
	return fmt.Sprintf("; full output indexed at %s — query with ctx_search", path)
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

func dropPassingNoise(lines []string) ([]string, int) {
	kept := make([]string, 0, len(lines))
	dropped := 0
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "=== RUN ") ||
			strings.HasPrefix(trim, "=== PAUSE ") ||
			strings.HasPrefix(trim, "=== CONT ") ||
			strings.HasPrefix(trim, "--- PASS:") {
			dropped++
			continue
		}
		kept = append(kept, line)
	}
	return kept, dropped
}

func collectDiagnosticLines(middle []string, limit int) []string {
	var out []string
	for _, line := range middle {
		low := strings.ToLower(line)
		if strings.Contains(low, "fail") ||
			strings.Contains(low, "error") ||
			strings.Contains(low, "panic") ||
			strings.Contains(low, "fatal") ||
			strings.Contains(low, "warn") {
			out = append(out, line)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func joinedLen(lines []string) int {
	total := max(0, len(lines)-1)
	for _, l := range lines {
		total += len(l)
	}
	return total
}
