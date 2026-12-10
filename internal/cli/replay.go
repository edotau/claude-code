package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/instruction"
	"github.com/edotau/claude-code/internal/verb"
)

// replayPolicies are the prompt triggers compared; the first is the unfiltered baseline, the last is the hook's own.
var replayPolicies = []instruction.ReplayPolicy{
	{Name: "every prompt"},
	{Name: "every prompt, floor 5", Floor: 5},
	{Name: "every prompt, floor 7", Floor: 7},
	{Name: "every prompt, floor 10", Floor: 10},
	{Name: "first prompt only", FirstOnly: true},
	{Name: "rules only, floor 7", Floor: 7, RulesOnly: true},
}

type indexReplayFlags struct {
	rootFlag, dbFlag, manifestFlag, projects, format string
	sessions, samples                                int
}

func runIndexReplay(ctx context.Context, args []string, streams verb.IO) int {
	var rf indexReplayFlags
	fs := flag.NewFlagSet("index replay", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&rf.rootFlag, "root", "", "instruction corpus root directory")
	fs.StringVar(&rf.dbFlag, "db", "", "instruction sqlite database path")
	fs.StringVar(&rf.manifestFlag, "manifest", "", "instruction manifest.json path")
	fs.StringVar(&rf.projects, "projects", "", "session transcripts directory (default: the Claude projects directory)")
	fs.IntVar(&rf.sessions, "sessions", 50, "most recent sessions to replay")
	fs.IntVar(&rf.samples, "samples", 8, "left-out sections to list for each policy")
	fs.StringVar(&rf.format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if len(pos) != 0 || rf.sessions < 0 || rf.samples < 0 || (rf.format != "text" && rf.format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, ""))
		return verb.ExitUsage
	}
	root, dbPath, manifest, err := instruction.ResolveDefaults(rf.rootFlag, rf.dbFlag, rf.manifestFlag)
	if err != nil {
		return verb.FailRuntime(streams, "index replay", err)
	}
	idx, err := openSearchIndex(ctx, root, dbPath, manifest)
	if err != nil {
		return verb.FailRuntime(streams, "index replay", err)
	}
	defer func() { _ = idx.Close() }()
	sessions, err := replaySessions(cmp.Or(rf.projects, filepath.Join(paths.ClaudeDir(), "projects")), rf.sessions)
	if err != nil {
		return verb.FailRuntime(streams, "index replay", err)
	}
	report, err := idx.Replay(ctx, sessions, replayPolicies, rf.samples)
	if err != nil {
		return verb.FailRuntime(streams, "index replay", err)
	}
	if rf.format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	formatReplayText(streams.Out, report)
	return verb.ExitOK
}

// replaySessions reads the typed prompts of the newest limit main-thread transcripts under dir.
func replaySessions(dir string, limit int) ([]instruction.ReplaySession, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*", "*.jsonl"))
	if err != nil {
		return nil, err
	}
	age := map[string]int64{}
	for _, f := range files {
		if info, err := os.Stat(f); err == nil {
			age[f] = info.ModTime().UnixNano()
		}
	}
	slices.SortFunc(files, func(a, b string) int { return cmp.Or(cmp.Compare(age[b], age[a]), cmp.Compare(a, b)) })
	var out []instruction.ReplaySession
	for _, f := range files[:min(len(files), limit)] {
		prompts, err := transcriptPrompts(f)
		if err != nil {
			return nil, err
		}
		if len(prompts) > 0 {
			out = append(out, instruction.ReplaySession{ID: strings.TrimSuffix(filepath.Base(f), ".jsonl"), Prompts: prompts})
		}
	}
	return out, nil
}

// transcriptRow is the part of a transcript line that tells a typed prompt from every other row.
type transcriptRow struct {
	Type      string `json:"type"`
	IsMeta    bool   `json:"isMeta"`
	IsSummary bool   `json:"isCompactSummary"` // the engine's own text after a compaction, never typed
	Message   struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// transcriptPrompts returns what the person typed, in order; a line that does not decode is skipped.
func transcriptPrompts(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []string
	r := bufio.NewReaderSize(f, 1<<20) // tool results make single lines of several megabytes
	for {
		line, err := r.ReadBytes('\n')
		var row transcriptRow
		typed := len(bytes.TrimSpace(line)) > 0 && json.Unmarshal(line, &row) == nil &&
			row.Type == "user" && !row.IsMeta && !row.IsSummary
		if text := typedText(row.Message.Content); typed && text != "" {
			out = append(out, text)
		}
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
	}
}

// typedText is a user row's own words: empty for a tool result and for the harness's tagged rows (<command-name>…).
func typedText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &blocks) != nil {
			return ""
		}
		var parts []string
		for _, b := range blocks {
			if b.Type == "tool_result" {
				return ""
			}
			if b.Type == "text" {
				parts = append(parts, b.Text)
			}
		}
		text = strings.Join(parts, "\n")
	}
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "<") || strings.HasPrefix(text, "[Request interrupted") {
		return ""
	}
	return text
}

func formatReplayText(w io.Writer, report instruction.ReplayReport) {
	fmt.Fprintf(w, "sessions: %d  prompts: %d\n", report.Sessions, report.Prompts)
	if len(report.Rows) == 0 || report.Prompts == 0 {
		return
	}
	base := max(report.Rows[0].Bytes, 1)
	fmt.Fprintf(w, "%-24s %8s %9s %10s %8s %9s\n", "POLICY", "TRIGGERS", "SECTIONS", "BYTES", "OF BASE", "LEFT OUT")
	for _, row := range report.Rows {
		fmt.Fprintf(w, "%-24s %8d %9d %10d %7d%% %9d\n",
			row.Policy.Name, row.Triggers, row.Sections, row.Bytes, row.Bytes*100/base, row.LeftOut)
	}
	for _, row := range report.Rows {
		if len(row.Left) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n%s leaves out, highest scores first:\n", row.Policy.Name)
		for _, left := range row.Left {
			prompt := textx.Truncate(strings.Join(strings.Fields(left.Prompt), " "), 60)
			fmt.Fprintf(w, "  %6.2f %-8s %s\n         on: %s\n", left.Score, left.Reason, left.Section, prompt)
		}
	}
}
