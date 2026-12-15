package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/dispatch/plan"
	"github.com/edotau/claude-code/internal/dispatch/review"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/verb"
)

const reviewAuditUsage = "usage: claude-code review audit <plan <file>|skill <dir|file>|debt [paths...]|--benchmark [targets...]> [--repo R] [--format text|json]"

func runReviewAudit(ctx context.Context, args []string, streams verb.IO) int {
	if hasBenchmarkFlag(args) {
		return runReviewBenchmarkAudit(ctx, args, streams)
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(streams.Out, reviewAuditUsage)
		return verb.ExitOK
	}
	switch args[0] {
	case "plan":
		return runReviewAuditPlan(ctx, args[1:], streams)
	case "skill":
		return runReviewAuditSkill(args[1:], streams)
	case "debt":
		return runReviewAuditDebt(ctx, args[1:], streams)
	case "benchmark":
		return runReviewBenchmarkAudit(ctx, args[1:], streams)
	default:
		fmt.Fprintf(streams.Err, "claude-code review audit: unknown mode %q\n%s\n", args[0], reviewAuditUsage)
		return verb.ExitUsage
	}
}

func runReviewAuditPlan(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("review audit plan", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "<plan-file>"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || (*format != "text" && *format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "<plan-file>"))
		return verb.ExitUsage
	}
	rep, err := plan.CheckFile(ctx, pos[0], withPreflight)
	if err != nil {
		return verb.FailRuntime(streams, "review audit plan", err)
	}
	verdict := "READY"
	var blocking []string
	for _, f := range rep.Findings {
		if f.Severity == status.SeverityHigh || f.Severity == status.SeverityMedium {
			verdict = "NEEDS CLARIFICATION"
			blocking = append(blocking, fmt.Sprintf("%s:%d %s", rep.Path, f.Line, f.Message))
		}
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"verdict": verdict, "report": rep, "unfixed": blocking})
	}
	fmt.Fprintln(streams.Out, verdict)
	for _, f := range rep.Findings {
		fmt.Fprintf(streams.Out, "  %s:%d  [%s] %s\n", rep.Path, f.Line, f.Severity, f.Message)
	}
	writeAuditUnfixed(streams.Out, blocking)
	return verb.ExitOK
}

func runReviewAuditSkill(args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("review audit skill", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "<dir|file>"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || (*format != "text" && *format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "<dir|file>"))
		return verb.ExitUsage
	}
	doc, err := loadSkillAuditDoc(pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "review audit skill", err)
	}
	findings := doc.Validate()
	verdict := "SHIP"
	var unfixed []string
	if len(findings) > 0 {
		verdict = "FIX REQUIRED"
		for _, f := range findings {
			unfixed = append(unfixed, fmt.Sprintf("%s:%d %s", f.Path, f.Line, f.Msg))
		}
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"verdict": verdict, "name": doc.Name, "findings": findings, "unfixed": unfixed})
	}
	fmt.Fprintln(streams.Out, verdict)
	for _, f := range findings {
		fmt.Fprintf(streams.Out, "  %s:%d  [%s] %s: %s\n", f.Path, f.Line, f.Level, f.Rule, f.Msg)
	}
	writeAuditUnfixed(streams.Out, unfixed)
	return verb.ExitOK
}

func loadSkillAuditDoc(target string) (*skilldoc.Doc, error) {
	info, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return skilldoc.ParseDir(target)
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSuffix(filepath.Base(target), filepath.Ext(target))
	doc := skilldoc.Parse(name, raw)
	doc.Dir = filepath.Dir(target)
	return doc, nil
}

func runReviewAuditDebt(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("review audit debt", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	repo := fs.String("root", "", "checkout root (default: the current checkout)")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "[paths...]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "review audit debt", nil, *format); code != -1 {
		return code
	}
	root, err := planRepoRoot(*repo)
	if err != nil {
		return verb.FailRuntime(streams, "review audit debt", err)
	}
	rep, err := review.ScanDebt(ctx, defaultGraphBackend(), root, pos)
	if err != nil {
		return verb.FailRuntime(streams, "review audit debt", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	fmt.Fprintln(streams.Out, "| Score | File(s) | Description | Impact | Risk | Effort |")
	fmt.Fprintln(streams.Out, "| --- | --- | --- | --- | --- | --- |")
	for _, item := range rep.Items[:min(len(rep.Items), 10)] {
		fmt.Fprintf(streams.Out, "| %d | %s | %s | %d | %d | %d |\n",
			item.Score, item.File, item.Description, item.Impact, item.Risk, item.Effort)
	}
	if len(rep.Items) == 0 {
		fmt.Fprintf(streams.Out, "debt: 0 hotspots across %d file(s)\n", rep.FilesScanned)
	}
	return verb.ExitOK
}

func writeAuditUnfixed(w io.Writer, items []string) {
	if len(items) == 0 {
		fmt.Fprintln(w, "UNFIXED: none")
		return
	}
	fmt.Fprintf(w, "UNFIXED: %s\n", strings.Join(items, "; "))
}
