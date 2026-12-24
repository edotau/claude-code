package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/hooks/remember"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/verb"
)

// recallCasesFile is where a bank keeps its eval cases, relative to the notes directory.
const recallCasesFile = "eval/recall.json"

func runMemoryEval(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("memory eval", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var bankDir, dbPath, file, root, format string
	var exitCode bool
	fs.StringVar(&bankDir, "bank", "", "memory notes directory")
	fs.StringVar(&dbPath, "db", "", "memory sqlite database path")
	fs.StringVar(&file, "file", "", "eval cases file (default <bank>/"+recallCasesFile+")")
	fs.StringVar(&root, "root", "", "directory the prompts are asked from (default: current directory)")
	fs.BoolVar(&exitCode, "exit-code", false, "exit 1 when a count is under the file's floor")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "[--file F] [--root <dir>] [--exit-code]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "memory eval", pos, format); code != -1 {
		return code
	}
	dir, db := resolveBankPaths(bankDir, dbPath)
	if file == "" {
		file = filepath.Join(dir, filepath.FromSlash(recallCasesFile))
	}
	cases, err := readRecallCases(file)
	if err == nil && root == "" {
		root, err = os.Getwd()
	}
	var rep memo.RecallEval
	if err == nil {
		rep, err = remember.EvalRecall(ctx, remember.Options{MemoryDir: dir, DBPath: db, StateDir: paths.StateDir()}, cases, root)
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code memory eval: %v\n", err)
		return verb.ExitRuntime
	}
	if format != "json" {
		formatRecallEval(streams.Out, rep)
	} else if code := verb.WriteJSONExit(streams, rep); code != verb.ExitOK {
		return code
	}
	if exitCode && len(rep.Regressed) > 0 {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

// readRecallCases decodes an eval case file of the current schema.
func readRecallCases(file string) (memo.RecallCases, error) {
	var cases memo.RecallCases
	raw, err := os.ReadFile(file)
	if err != nil {
		return cases, fmt.Errorf("read cases: %w", err)
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		return cases, fmt.Errorf("decode %s: %w", file, err)
	}
	if cases.Schema != memo.RecallCasesSchema || len(cases.Cases) == 0 {
		return cases, fmt.Errorf("%s: want schema %d with at least one case", file, memo.RecallCasesSchema)
	}
	return cases, nil
}

// formatRecallEval prints the counts, then each case that missed with what it wanted and what it got.
func formatRecallEval(w io.Writer, rep memo.RecallEval) {
	fmt.Fprintf(w, "first: %d/%d  top5: %d/%d  mrr: %.3f  quiet: %d/%d\n",
		rep.First, rep.Wanted, rep.Top5, rep.Wanted, rep.MRR, rep.Quiet, rep.Unwanted)
	fmt.Fprintf(w, "injected: %d bytes in %d lines  median: %d us\n", rep.Bytes, rep.Lines, rep.MedianMicros)
	for _, r := range rep.Results {
		if r.Pass {
			continue
		}
		want := "nothing"
		if len(r.Want) > 0 {
			want = strings.Join(r.Want, " | ")
		}
		fmt.Fprintf(w, "miss  %s\n      want %s (place %d)\n      got  %s\n",
			textx.Truncate(r.Prompt, 72), want, r.Place, strings.Join(r.Got[:min(len(r.Got), 3)], ", "))
	}
	for _, line := range rep.Regressed {
		fmt.Fprintf(w, "regressed: %s\n", line)
	}
}
