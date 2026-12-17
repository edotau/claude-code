package codemode

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/status"
	graphserve "github.com/edotau/claude-code/internal/tools/codegraph/serve"
	"github.com/edotau/claude-code/internal/tools/ctxstore"
)

const (
	defaultGoroutinesBytes = 16 << 10
	minCompactBytes        = 768
	clipFooterBytes        = 120
)

// PreviewGoroutines runs req for a model-facing caller: text past max_output_bytes is indexed and cut to a preview.
func (h *Hub) PreviewGoroutines(ctx context.Context, req GoroutinesRequest) (GoroutinesResult, error) {
	res, err := h.ExecGoroutines(ctx, req)
	res.Outputs = nil
	if err != nil || req.MaxOutputBytes < 0 || res.Status == status.WorkRunning || strings.TrimSpace(req.AwaitID) != "" {
		return res, err
	}
	return previewTasks(ctx, res, cmp.Or(req.MaxOutputBytes, defaultGoroutinesBytes)), nil
}

// previewer cuts text to share bytes and indexes the whole of it under one run's spill prefix.
type previewer struct {
	store   *ctxstore.Store
	openErr error
	run     string
	share   int
}

// previewTasks returns res with each output as plain text in a script result and all text held to a share of total.
func previewTasks(ctx context.Context, res GoroutinesResult, total int) GoroutinesResult {
	res.Tasks = slices.Clone(res.Tasks)
	sizes := []int{len(res.Error)}
	for i := range res.Tasks {
		t := &res.Tasks[i]
		if _, ok := t.Output.(ScriptResult); !ok && t.Output != nil {
			t.Output = ScriptResult{Schema: ScriptSchema, Stdout: taskText(t.Output)}
		}
		sizes = append(sizes, outputBytes(t.Output), len(t.Error))
	}
	p := previewer{run: "exec:goroutines-" + strings.ToLower(rand.Text()[:10]), share: fairShare(sizes, total)}
	if !slices.ContainsFunc(sizes, func(n int) bool { return n > p.share }) {
		return res
	}
	p.store, p.openErr = openCtxStore(ctx, nil)
	if p.store != nil {
		defer func() { _ = p.store.Close() }()
	}
	for i := range res.Tasks {
		t := &res.Tasks[i]
		if outputBytes(t.Output) > p.share {
			t.Output = p.output(ctx, t.Key, t.Output)
		}
		t.Error, _ = p.text(ctx, t.Key+"-error", t.Error, "")
	}
	res.Error, _ = p.text(ctx, "run-error", res.Error, "")
	return res
}

// output replaces an oversized output with a script result holding its preview; an earlier spill path is kept.
func (p previewer) output(ctx context.Context, key string, whole any) ScriptResult {
	out := ScriptResult{Schema: ScriptSchema}
	if sr, ok := whole.(ScriptResult); ok {
		out.ExitCode, out.SpillPath, out.DurationMS, out.Truncated = sr.ExitCode, sr.SpillPath, sr.DurationMS, sr.Truncated
	}
	text := taskText(whole)
	out.Stdout, out.SpillPath = p.text(ctx, key, text, out.SpillPath)
	out.Truncated = out.Truncated || out.Stdout != text || out.SpillPath != ""
	return out
}

// text returns s unchanged when it fits, else its preview and the path that holds the whole of it, if any.
func (p previewer) text(ctx context.Context, key, s, spill string) (string, string) {
	if len(s) <= p.share {
		return s, spill
	}
	spillErr := p.openErr
	if spill == "" && p.store != nil {
		idx, err := p.store.Index(ctx, memo.CtxIndexRequest{
			Schema: memo.CtxSchema, Kind: "execution", Label: "run_goroutines " + key, Path: p.run + "-" + key, Content: s,
		})
		spill, spillErr = idx.Path, err
	}
	if spill != "" && p.share >= minCompactBytes {
		preview, _ := ctxstore.CompactPreview(s, p.share, spill)
		return preview, spill
	}
	where := cmp.Or(spill, "not indexed: context store unavailable")
	if spill == "" && spillErr != nil {
		where = "not indexed: " + spillErr.Error()
	}
	footerBytes := max(clipFooterBytes, len(fmt.Sprintf("\n[%d bytes cut; %s]", len(s), where)))
	head := strings.ToValidUTF8(s[:max(0, p.share-footerBytes)], "")
	return fmt.Sprintf("%s\n[%d bytes cut; %s]", head, len(s)-len(head), where), spill
}

// outputBytes is the larger of an output's rendered and serialized sizes, since callers receive either.
func outputBytes(out any) int {
	if out == nil {
		return 0
	}
	raw, _ := json.Marshal(out)
	return max(len(raw), len(taskText(out)))
}

// fairShare returns the largest cap per text that keeps the sum of sizes within total.
func fairShare(sizes []int, total int) int {
	sorted := slices.Sorted(slices.Values(sizes))
	left := total
	for i, n := range sorted {
		if share := left / (len(sorted) - i); n > share {
			return share
		}
		left -= n
	}
	return total
}

// taskText renders one task output as the plain lines a model reads, without JSON escaping where the shape is known.
func taskText(out any) string {
	switch v := out.(type) {
	case nil:
		return ""
	case ScriptResult:
		text := strings.TrimSpace(v.Stdout)
		if s := strings.TrimSpace(v.Stderr); s != "" {
			text = strings.TrimSpace(text + "\n[stderr] " + s)
		}
		return text
	case graph.Result:
		return graphserve.Format(v)
	case map[string]any:
		if content, ok := v["content"].(string); ok {
			return fmt.Sprintf("%v (%v lines, truncated=%v)\n%s", v["path"], v["lines"], v["truncated"], content)
		}
		for _, field := range []string{"matches", "files"} {
			if lines, ok := v[field].([]string); ok {
				head := fmt.Sprintf("count=%v", v["count"])
				if trunc, ok := v["truncated"]; ok {
					head += fmt.Sprintf(" truncated=%v", trunc)
				}
				return head + "\n" + strings.Join(lines, "\n")
			}
		}
	}
	raw, err := json.Marshal(out)
	if err != nil || string(raw) == "null" {
		return ""
	}
	if len(raw) > minCompactBytes {
		if lines, err := json.MarshalIndent(out, "", " "); err == nil {
			return string(lines)
		}
	}
	return string(raw)
}
