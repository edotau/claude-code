package cli

import (
	"os"

	"github.com/edotau/claude-code/internal/agent/inspect"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
)

var checkPage = helptext.Page{Usage: "claude-code agents lint [--format text|json] [paths...]",
	About: "Compile or type-check and lint each file with its project's own tools:\n" +
		"Go, Python, TypeScript/JavaScript, Rust, shell, Markdown, YAML. Never runs\n" +
		"tests, installs nothing, reads no network. No paths: the files changed\n" +
		"against HEAD plus untracked ones. A missing or unconfigured tool is skipped.",
	Hint: "Exit 0 all ok or skipped, 1 a finding, 2 usage (a path that does not exist)."}

// cmdAgentsLint is `agents lint [--format text|json] [paths...]`.
func cmdAgentsLint(args []string) int {
	fs := helptext.NewFlagSet("agents lint", checkPage)
	format := helptext.FormatFlag(fs)
	pos, err := helptext.ParseArgs(fs, args)
	if err != nil {
		return helptext.ExitCode(err)
	}
	if err := helptext.CheckFormat(*format); err != nil {
		return helptext.BadFormat("agents lint", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return helptext.Fail("agents lint: %v", err)
	}
	return inspect.Lint(inspect.LintOptions{Dir: cwd, Paths: pos, JSON: *format == helptext.JSON,
		Out: os.Stdout, Err: os.Stderr})
}
