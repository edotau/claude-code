package guide

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph"
	"github.com/edotau/claude-code/internal/tools/codegraph/serve"
)

const (
	maxGraphTokens     = 4
	maxGraphTokenChars = 3000
	graphSliceMaxLines = 80
	graphExpandTimeout = 350 * time.Millisecond
)

var (
	reFencedCode = regexp.MustCompile("(?s)```.*?```")
	reInlineCode = regexp.MustCompile("`[^`\n]+`")
	reGraphToken = regexp.MustCompile(`(?:^|\s)@(slice|impact):([A-Za-z0-9_./:#-]+)`)
)

type graphToken struct {
	kind   string
	target string
}

// stripCodeSpans masks fenced and inline code spans so literal examples never expand as tokens.
func stripCodeSpans(text string) string {
	return reInlineCode.ReplaceAllString(reFencedCode.ReplaceAllString(text, " "), " ")
}

// findGraphTokens extracts deduplicated @slice: and @impact: prompt tokens, skipping already-expanded prompts.
func findGraphTokens(rawPrompt, typedPrompt string) []graphToken {
	if strings.Contains(rawPrompt, "<codegraph-context>") {
		return nil
	}
	if !strings.Contains(typedPrompt, "@slice:") && !strings.Contains(typedPrompt, "@impact:") {
		return nil
	}
	cleaned := stripCodeSpans(typedPrompt)
	seen := make(map[string]bool, maxGraphTokens)
	var out []graphToken
	for _, idx := range reGraphToken.FindAllStringSubmatchIndex(cleaned, -1) {
		end := idx[1]
		if end < len(cleaned) && !isGraphTokenBoundary(cleaned[end]) {
			continue
		}
		kind := cleaned[idx[2]:idx[3]]
		target := cleaned[idx[4]:idx[5]]
		key := kind + ":" + target
		if target == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, graphToken{kind: kind, target: target})
		if len(out) >= maxGraphTokens {
			break
		}
	}
	return out
}

func isGraphTokenBoundary(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '.', ',', ';', '?', '!':
		return true
	}
	return false
}

// expandGraphTokens resolves @slice: and @impact: tokens in-process against the read-only codegraph index.
func (h *handler) expandGraphTokens(ctx context.Context, in event.HookInput) string {
	if in.Event != event.UserPromptSubmit || strings.TrimSpace(in.CWD) == "" {
		return ""
	}
	tokens := findGraphTokens(in.Prompt, in.TypedPrompt())
	if len(tokens) == 0 {
		return ""
	}
	tctx, cancel := context.WithTimeout(ctx, graphExpandTimeout)
	defer cancel()
	svc := codegraph.NewService(h.stateDir)
	var blocks []string
	for _, tok := range tokens {
		if block := queryGraphToken(tctx, svc, in.CWD, tok); block != "" {
			blocks = append(blocks, block)
		}
	}
	if len(blocks) == 0 {
		return ""
	}
	return "<codegraph-context>\n" + strings.Join(blocks, "\n\n") + "\n</codegraph-context>"
}

func queryGraphToken(ctx context.Context, svc *codegraph.Service, cwd string, tok graphToken) string {
	q := graph.Query{Root: cwd, Targets: []string{tok.target}, Sync: graph.SyncSkip}
	if tok.kind == "slice" {
		q.Op = graph.OpSlice
		q.NoCallers = true
		q.MaxLines = graphSliceMaxLines
	} else {
		q.Op = graph.OpImpact
	}
	res, err := svc.Query(ctx, q)
	if err != nil {
		return ""
	}
	if tok.kind == "slice" && len(res.Slices) == 0 {
		return ""
	}
	if tok.kind == "impact" && len(res.Hits) == 0 && len(res.Surfaces) == 0 {
		return ""
	}
	body := strings.TrimSpace(serve.Format(res))
	if body == "" {
		return ""
	}
	if len(body) > maxGraphTokenChars {
		body = trimUTF8Prefix(body, maxGraphTokenChars) + "\n…[truncated]"
	}
	return "### @" + tok.kind + ":" + tok.target + "\n" + body
}
