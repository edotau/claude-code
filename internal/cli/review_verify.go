package cli

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/edotau/claude-code/internal/dispatch/review"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/verb"
)

const reviewVerifyLine = "claude-code review verify [<paths>...] [--base REF] [--all] [--test] [--root R] [--format text|json]"

func runReviewVerify(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("review verify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	base := fs.String("base", "main", "compare working tree against merge base of this ref and HEAD")
	repo := fs.String("root", "", "checkout root (default: the current checkout)")
	all := fs.Bool("all", false, "check the whole repository instead of touched files")
	test := fs.Bool("test", false, "include go test -race on touched packages (or ./... with --all)")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(reviewVerifyLine))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "review verify", nil, *format); code != -1 {
		return code
	}
	root, err := planRepoRoot(*repo)
	if err != nil {
		return verb.FailRuntime(streams, "review verify", err)
	}
	rep, err := review.Verify(ctx, review.VerifyOptions{
		Repo: root, Base: *base, Paths: pos, All: *all, Test: *test,
	})
	if err != nil {
		return verb.FailRuntime(streams, "review verify", err)
	}
	return writeVerifyReport(streams, *format, rep)
}

func writeVerifyReport(streams verb.IO, format string, rep review.VerifyReport) int {
	if format == "json" {
		if jc := verb.WriteJSONExit(streams, rep); jc != verb.ExitOK {
			return jc
		}
	} else {
		renderVerifyText(streams.Out, rep)
	}
	if !rep.Passed {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func renderVerifyText(w io.Writer, rep review.VerifyReport) {
	status := "pass"
	if !rep.Passed {
		status = "fail"
	}
	fmt.Fprintf(w, "verify (%s): %s  checks=%d  files=%d  %dms\n",
		rep.Scope, status, len(rep.Checks), rep.Files, rep.DurationMS)
	if rep.Note != "" {
		fmt.Fprintf(w, "  %s\n", rep.Note)
	}
	for _, c := range rep.Checks {
		line := fmt.Sprintf("  %-10s %-4s %5dms  %s", c.Name, c.Status, c.DurationMS, c.Summary)
		fmt.Fprintln(w, textx.Truncate(line, 100))
		if c.Status == "fail" && c.Output != "" {
			fmt.Fprintln(w, c.Output)
		}
	}
}
