package ctxstore

import (
	"cmp"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/memo"
)

var fenceLangByExt = map[string]string{
	".go": "go", ".py": "python", ".js": "javascript", ".mjs": "javascript", ".cjs": "javascript",
	".ts": "typescript", ".tsx": "tsx", ".jsx": "jsx", ".rs": "rust", ".c": "c", ".h": "c",
	".cpp": "cpp", ".hpp": "cpp", ".cs": "csharp", ".java": "java", ".rb": "ruby", ".php": "php",
	".sh": "bash", ".bash": "bash", ".zsh": "bash", ".ps1": "powershell", ".sql": "sql",
	".json": "json", ".jsonc": "json", ".jsonl": "json", ".yaml": "yaml", ".yml": "yaml",
	".toml": "toml", ".md": "markdown", ".html": "html", ".xml": "xml", ".css": "css", ".diff": "diff",
}

// FormatSearch renders a CtxSearchResult into compact, dynamically-fenced Markdown for model consumption.
func FormatSearch(res memo.CtxSearchResult) string {
	var b strings.Builder
	scope := string(res.Scope)
	if len(res.Paths) > 0 {
		scope = strings.Join(res.Paths, ", ")
	}
	order := "relevance"
	if res.Reverse {
		order = "reverse (tail-first)"
	}
	fmt.Fprintf(&b, "ctx_search: %d/%d hits | scope=%s | order=%s", res.Returned, res.TotalMatches, scope, order)
	if res.IndexedFiles > 0 {
		fmt.Fprintf(&b, " | jit_indexed=%d (%s)", res.IndexedFiles, FormatBytes(res.IndexedBytes))
	}
	b.WriteByte('\n')
	if len(res.SkippedDirs) > 0 {
		preview := res.SkippedDirs[:min(len(res.SkippedDirs), 8)]
		fmt.Fprintf(&b, "skipped_subdirs: %s\n", strings.Join(preview, ", "))
	}
	if len(res.Hits) == 0 {
		b.WriteString("no matching chunks\n")
		return strings.TrimRight(b.String(), "\n")
	}
	for i, h := range res.Hits {
		fmt.Fprintf(&b, "\n### %d. %s:%d-%d [%s] (rrf=%.4f, matches=%d)\n",
			i+1, h.Path, h.StartLine, h.EndLine, h.Context, h.RRFScore, h.Matches)
		b.WriteString(FencedBlock(h.Snippet, inferLang(h.Path)))
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatExec renders a CtxExecResult concisely with byte savings and indexed spill path.
func FormatExec(res memo.CtxExecResult) string {
	status := "ok"
	if !res.OK {
		status = "failed"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[ctx_execute: %s, exit %d, %dms, %s -> %s",
		status, res.ExitCode, res.DurationMS, FormatBytes(int64(res.RawBytes)), FormatBytes(int64(res.ReturnedBytes)))
	if res.Path != "" {
		fmt.Fprintf(&b, ", indexed=%s", res.Path)
	}
	b.WriteString("]\n")
	if strings.TrimSpace(res.Output) != "" {
		b.WriteString(strings.TrimRight(res.Output, "\n"))
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatBatch renders a CtxBatchResult concisely with command counts, byte savings, and indexed path.
func FormatBatch(res memo.CtxBatchResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[ctx_batch: %d cmds (%d failed), %dms, %s -> %s, indexed=%s]\n",
		res.CommandsRun, res.Failed, res.DurationMS,
		FormatBytes(int64(res.RawBytes)), FormatBytes(int64(res.ReturnedBytes)), res.Path)
	if strings.TrimSpace(res.Content) != "" {
		b.WriteString(strings.TrimRight(res.Content, "\n"))
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatStats renders cumulative context-store byte and token savings as compact text.
func FormatStats(st memo.CtxStats) string {
	return fmt.Sprintf(
		"session=%s  calls=%d  raw=%s  returned=%s  saved=%s (%.1f%%, ~%d tokens)\nsources=%d  chunks=%d  db=%s  preview_cap=%s  auto_index_cap=%s",
		st.SessionID, st.Calls, FormatBytes(st.TotalRawBytes), FormatBytes(st.TotalReturnedBytes),
		FormatBytes(st.KeptOutBytes), st.SavingsPercent, st.TokensKeptOut,
		st.SourcesCount, st.ChunksCount, FormatBytes(st.DBSizeBytes),
		FormatBytes(int64(st.MaxPreviewBytes)), FormatBytes(st.MaxAutoIndexBytes),
	)
}

// FormatResume renders session recovery pointers and recent context-store operations.
func FormatResume(res memo.CtxResume) string {
	if res.Event != nil {
		ev := res.Event
		return fmt.Sprintf("event #%d: tool=%s kind=%s path=%s exit=%d (%s -> %s)\n%s",
			ev.Seq, ev.Tool, ev.Kind, cmp.Or(ev.Path, "-"), ev.ExitCode,
			FormatBytes(int64(ev.RawBytes)), FormatBytes(int64(ev.ReturnedBytes)), ev.Body)
	}
	var b strings.Builder
	b.WriteString(FormatStats(res.Stats))
	b.WriteString("\nrecent_sources:")
	if len(res.RecentSources) == 0 {
		b.WriteString(" none")
	}
	for _, src := range res.RecentSources {
		fmt.Fprintf(&b, "\n  - %s (%s, %s, %d chunks)", src.Path, src.Kind, FormatBytes(int64(src.BytesTotal)), src.ChunkCount)
	}
	return b.String()
}

// FencedBlock wraps content in a CommonMark-safe dynamic backtick fence longer than any internal backtick run.
func FencedBlock(content, lang string) string {
	norm := strings.TrimRight(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	fence := strings.Repeat("`", max(3, maxBacktickRun(norm)+1))
	return fence + lang + "\n" + norm + "\n" + fence
}

func maxBacktickRun(s string) int {
	best, cur := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			cur++
			best = max(best, cur)
		} else {
			cur = 0
		}
	}
	return best
}

func inferLang(filePath string) string {
	ext := strings.ToLower(filepath.Ext(filePath))
	if lang, ok := fenceLangByExt[ext]; ok {
		return lang
	}
	return "text"
}
