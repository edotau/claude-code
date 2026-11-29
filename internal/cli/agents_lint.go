package cli

import (
	"os"

	"github.com/edotau/claude-code/internal/agent/inspect"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
)

var checkPage = helptext.Page{Usage: "claude-code agents lint [--recursive] [--format text|json] [paths...]",
	About: "Compile or type-check and lint each file with its project's own tools:\n" +
		"Go, Python, TypeScript/JavaScript, Rust, shell, Markdown, YAML. Never runs\n" +
		"tests, installs nothing, reads no network. Also the size and complexity\n" +
		"caps (complexity, quality rows), counting only what differs from HEAD.\n" +
		"Vets the edit's tree: each Go package's direct in-module imports and\n" +
		"importers also get a `vet (tree)` row (one hop, never ./...).\n" +
		"No paths: the files changed\n" +
		"against HEAD plus untracked ones. A directory means its own files (one\n" +
		"package); --recursive takes the whole tree and is refused to dispatched agents.\n" +
		"A missing or unconfigured tool is skipped.",
	Hint: "Exit 0 all ok or skipped, 1 a finding, 2 usage (a path that does not exist)."}

// cmdAgentsLint is `agents lint [--recursive] [--format text|json] [paths...]`.
func cmdAgentsLint(args []string) int {
	fs := helptext.NewFlagSet("agents lint", checkPage)
	format := helptext.FormatFlag(fs)
	recursive := fs.Bool("recursive", false, "expand a directory to its whole tree, not just its own files")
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
	return inspect.Lint(inspect.LintOptions{Dir: cwd, Paths: pos, Recursive: *recursive, JSON: *format == helptext.JSON,
		Out: os.Stdout, Err: os.Stderr})
}
