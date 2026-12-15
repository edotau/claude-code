package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	graphserve "github.com/edotau/claude-code/internal/tools/codegraph/serve"
	"github.com/edotau/claude-code/internal/tools/ctxstore"
)

const (
	defaultGoroutinesBytes = 16 << 10
	minTaskPreviewBytes    = 1 << 10
)

// PreviewGoroutines runs req for a model-facing caller: outputs past max_output_bytes are indexed and cut to a preview.
func (h *Hub) PreviewGoroutines(ctx context.Context, req GoroutinesRequest) (GoroutinesResult, error) {
	res, err := h.ExecGoroutines(ctx, req)
	if err != nil || req.MaxOutputBytes < 0 {
		return res, err
	}
	total := req.MaxOutputBytes
	if total == 0 {
		total = defaultGoroutinesBytes
	}
	return previewTasks(ctx, res, total), nil
}

// previewTasks returns res with oversized task outputs replaced by previews and the duplicate outputs map dropped.
func previewTasks(ctx context.Context, res GoroutinesResult, total int) GoroutinesResult {
	res.Outputs = nil
	texts := make([]string, len(res.Tasks))
	sizes := make([]int, len(res.Tasks))
	for i, t := range res.Tasks {
		texts[i] = taskText(t.Output)
		sizes[i] = len(texts[i])
	}
	share := fairShare(sizes, total)
	if !slices.ContainsFunc(sizes, func(n int) bool { return n > share }) {
		return res
	}
	st, err := openCtxStore(ctx, nil)
	if err != nil {
		return res
	}
	defer func() { _ = st.Close() }()
	res.Tasks = slices.Clone(res.Tasks)
	stamp := time.Now().UnixMilli()
	for i := range res.Tasks {
		if sizes[i] > share {
			res.Tasks[i].Output = previewTask(ctx, st, res.Tasks[i].Key, texts[i], stamp, share, res.Tasks[i].Output)
		}
	}
	return res
}

// previewTask indexes text and returns its preview; an output that cannot be indexed is returned whole.
func previewTask(ctx context.Context, st *ctxstore.Store, key, text string, stamp int64, share int, whole any) any {
	idx, err := st.Index(ctx, memo.CtxIndexRequest{
		Schema: memo.CtxSchema, Kind: "execution", Label: "run_goroutines " + key,
		Path: fmt.Sprintf("exec:goroutines-%d-%s", stamp, key), Content: text,
	})
	if err != nil {
		return whole
	}
	out := ScriptResult{Schema: ScriptSchema, Truncated: true, SpillPath: idx.Path}
	if sr, ok := whole.(ScriptResult); ok {
		out.ExitCode = sr.ExitCode
	}
	out.Stdout, _ = ctxstore.CompactPreview(text, share, idx.Path)
	return out
}

// fairShare returns the largest per-task cap that keeps the sum within total, never below minTaskPreviewBytes.
func fairShare(sizes []int, total int) int {
	sorted := slices.Sorted(slices.Values(sizes))
	left := total
	for i, n := range sorted {
		share := left / (len(sorted) - i)
		if n > share {
			return max(share, minTaskPreviewBytes)
		}
		left -= n
	}
	return max(total, minTaskPreviewBytes)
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
				return fmt.Sprintf("count=%v\n%s", v["count"], strings.Join(lines, "\n"))
			}
		}
	}
	raw, err := json.Marshal(out)
	if err != nil || string(raw) == "null" {
		return ""
	}
	if len(raw) > minTaskPreviewBytes {
		if lines, err := json.MarshalIndent(out, "", " "); err == nil {
			return string(lines)
		}
	}
	return string(raw)
}
