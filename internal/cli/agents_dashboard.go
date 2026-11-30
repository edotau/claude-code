package cli

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/edotau/claude-code/internal/agent/tree"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// treeFlags are the shared scope and detail flags of `agents tree` and `agents dashboard`.
type treeFlags struct {
	days    *int
	session *string
	detail  *bool
	files   *bool
	jobs    *bool
}

func bindTreeFlags(fs *flag.FlagSet) *treeFlags {
	return &treeFlags{
		days:    fs.Int("days", 1, "last N days; ignored with --session or --jobs"),
		session: fs.String("session", "", "scope to one session id (every project dir is searched)"),
		detail:  fs.Bool("detail", false, "also show idle, stale and finished work; expand dispatch task, route and id"),
		files:   fs.Bool("files", false, "show each leaf's dirty files and note, and the free files"),
		jobs:    fs.Bool("jobs", false, "list all active dispatches machine-wide (skips session scan)"),
	}
}

func (f *treeFlags) validate() error {
	if *f.jobs && *f.session != "" {
		return errors.New("--jobs and --session cannot be combined")
	}
	return nil
}

func (f *treeFlags) toTree(jsonOut bool, interval time.Duration) (tree.Options, tree.View) {
	all := *f.detail || *f.session != "" // a named session shows whole; json always does
	opts := tree.Options{Days: *f.days, Session: *f.session, Files: *f.files, Jobs: *f.jobs,
		Steps: *f.detail && jsonOut}
	return opts, tree.View{JSON: jsonOut, All: all, Interval: interval}
}

// dashboardPage is `agents dashboard -h`.
var dashboardPage = helptext.Page{
	Usage: "claude-code agents dashboard [flags]",
	About: "Walk the live tree of sessions, subagents and dispatches (--jobs for active dispatches only): " +
		"↑/↓ (or k/j) move, →/← (or l/h) expand and collapse, Enter expands details, o follows output, m opens chat, q or Esc leaves. " +
		"The listing reloads every --interval and the layout follows a terminal resize. Needs a terminal; on Windows it prints the tree once.",
	Hint: "Exit 0; 1 not a terminal or a failed load; 2 usage.",
}

// cmdAgentsDashboard is `agents dashboard`, the interactive tree; `agents tree` stays the plain listing.
func cmdAgentsDashboard(args []string) int {
	fs := helptext.NewFlagSet("agents dashboard", dashboardPage)
	tf := bindTreeFlags(fs)
	interval := fs.Duration("interval", 2*time.Second, "listing reload interval, at least 500ms")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	if fs.NArg() > 0 || *interval < 500*time.Millisecond {
		fmt.Fprintln(os.Stderr, "agents dashboard: takes no arguments and an --interval of at least 500ms")
		return 2
	}
	if err := tf.validate(); err != nil {
		fmt.Fprintln(os.Stderr, "agents dashboard:", err)
		return 2
	}
	opts, v := tf.toTree(false, *interval)
	if runtime.GOOS == "windows" {
		return tree.Show(paths.ConfigDir(), opts, v)
	}
	if !proc.IsTerminal(os.Stdin) || !proc.IsTerminal(os.Stdout) {
		fmt.Fprintln(os.Stderr, "agents dashboard: needs a terminal; piped, use `claude-code agents tree`")
		return 1
	}
	return tree.Dashboard(paths.ConfigDir(), opts, v)
}
