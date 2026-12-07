package cli

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
)

// TestSpecDispatch pins how one spec routes words and flags: the level below a subcommand takes mode flags.
func TestSpecDispatch(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	var got string
	rec := func(name string) subVerbHandler {
		return func(_ context.Context, args []string, _ IO) int {
			got = name + ":" + strings.Join(args, ",")
			return ExitOK
		}
	}
	verb := subVerbSpec{name: "tool", valueFlags: []string{"sync"}, commands: []command{
		{name: "stats", group: "INDEX", summary: "counts", run: rec("stats")},
		{name: "sync", group: "INDEX", summary: "refresh", run: rec("sync"), alias: "refresh"},
	}}
	modes := verb.under("agents")
	bare := verb
	bare.fallback, bare.bare = rec("bare"), true

	cases := []struct {
		name string
		spec subVerbSpec
		args []string
		want string
		code int
	}{
		{"subcommand keeps its flags", verb, []string{"stats", "--x"}, "stats:--x", ExitOK},
		{"alias runs the same handler", verb, []string{"refresh"}, "sync:", ExitOK},
		{"unknown subcommand", verb, []string{"nosuch"}, "", ExitUsage},
		{"no subcommand and no fallback", verb, nil, "", ExitUsage},
		{"help prints the page", verb, []string{"-h"}, "", ExitOK},
		{"mode flag picks the command", modes, []string{"--stats", "a"}, "stats:a", ExitOK},
		{"pre-flag word still runs", modes, []string{"stats", "a"}, "stats:a", ExitOK},
		{"value flag keeps its value", modes, []string{"--sync", "skip", "--stats"}, "stats:--sync,skip", ExitOK},
		{"same name alone is the mode", modes, []string{"--sync"}, "sync:", ExitOK},
		{"same name before a flag is the mode", modes, []string{"--sync", "--full"}, "sync:--full", ExitOK},
		{"modes with nothing picked", modes, nil, "", ExitUsage},
		{"bare form takes stray words", bare, []string{"word"}, "bare:word", ExitOK},
		{"bare form prints its own help", bare, []string{"-h"}, "bare:-h", ExitOK},
		{"bare form still has subcommands", bare, []string{"stats"}, "stats:", ExitOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got = ""
			var out, errOut bytes.Buffer
			code := dispatchSubVerb(context.Background(), tc.args, IO{Out: &out, Err: &errOut}, tc.spec)
			if code != tc.code || got != tc.want {
				t.Errorf("dispatch(%q) = %d ran %q, want %d ran %q", tc.args, code, got, tc.code, tc.want)
			}
		})
	}
}

// TestSpecHelpSortsGroupsAndRows feeds the generator rows out of order: groups and rows come out A to Z, FLAGS last.
func TestSpecHelpSortsGroupsAndRows(t *testing.T) {
	spec := subVerbSpec{
		name:  "tool",
		flags: []helpRow{{"--zeta", "z"}, {"--alpha", "a"}},
		commands: []command{
			{name: "write", group: "store", summary: "w"},
			{name: "read", group: "store", summary: "r"},
			{name: "check", group: "audit", summary: "c"},
		},
		notes: []string{"A closing note."},
	}
	var page bytes.Buffer
	spec.help(&page)
	headings, rows := pageRows(page.String())
	if want := []string{"AUDIT", "STORE", flagsGroup}; !slices.Equal(headings, want) {
		t.Errorf("headings = %q, want %q", headings, want)
	}
	if got := rows["STORE"]; !slices.Equal(got, []string{"read", "write"}) {
		t.Errorf("rows under STORE = %q, want read then write", got)
	}
	if got := rows[flagsGroup]; !slices.Equal(got, []string{"--alpha", "--zeta"}) {
		t.Errorf("flag rows = %q, want --alpha then --zeta", got)
	}
	var deep bytes.Buffer
	spec.under("agents").help(&deep)
	if got := positionalRows(deep.String()); len(got) > 0 {
		t.Errorf("one level down the commands still list as words: %q", got)
	}
}

// TestUsageWithoutFlags rewrites hand-written usage lines for a page that lists FLAGS: only optional flags go.
func TestUsageWithoutFlags(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"optional flags and a nested group", "usage: claude-code tool run <file> [--a A] [--b K [--c]] [--format text|json]\n",
			"usage: claude-code tool run <file> [flags]\n"},
		{"required flag and word choices stay", "usage: claude-code tool ls [x|y] --from <agent> [--all]\n",
			"usage: claude-code tool ls [x|y] --from <agent> [flags]\n"},
		{"repeatable flag leaves no dots; flags precede the passthrough",
			"usage: claude-code tool go [--k K]... [--m M]\n       [--dry-run] -- <task|->\n",
			"usage: claude-code tool go [flags] -- <task|->\n"},
		{"each command form keeps its own line", "usage: claude-code tool [--format F]\n       claude-code tool --revert [--dry-run]\n",
			"usage: claude-code tool [flags]\n       claude-code tool --revert [flags]\n"},
		{"a long form wraps under the usage column",
			"usage: claude-code tool settle <patch-id> <finding-id> --resolution fix|contest|escalate --reason <text> [--cite C]\n",
			"usage: claude-code tool settle <patch-id> <finding-id> --resolution\n" +
				"       fix|contest|escalate --reason <text> [flags]\n"},
	}
	for _, tc := range cases {
		if got := usageWithoutFlags(tc.in); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

// TestEveryHelpPageRunsAndStopsNesting walks each registered verb: help exits 0 and nothing nests past one subcommand.
func TestEveryHelpPageRunsAndStopsNesting(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	app := DefaultApp(nil)

	menuPage := helpOf(t, app)
	visible := map[string]bool{}
	for _, v := range app.verbs {
		visible[v.Name] = true
	}
	subPages := 0
	for name := range app.byName {
		if strings.HasPrefix(name, "__") {
			continue
		}
		if listed := strings.Contains(menuPage, "\n  "+name+" "); listed != visible[name] {
			t.Errorf("main menu lists %q = %v, want %v", name, listed, visible[name])
		}
		page := helpOf(t, app, name)
		for _, sub := range positionalRows(page) {
			subPage := helpOf(t, app, name, sub)
			if subPage == page {
				continue // an argument (doctor's areas), not a subcommand
			}
			subPages++
			if deeper := positionalRows(subPage); len(deeper) > 0 {
				t.Errorf("%s %s lists a second subcommand level %q; below a subcommand actions are flags", name, sub, deeper)
			}
		}
	}
	if subPages == 0 {
		t.Fatal("walked no subcommand page: the page parser no longer reads the help layout")
	}
	t.Logf("%d verbs, %d subcommand pages", len(app.byName), subPages)
}

// helpOf runs path with -h in-process and returns stdout; help must exit 0 and touch nothing.
func helpOf(t *testing.T, app *App, path ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	args := append(slices.Clone(path), "-h")
	if code := app.Run(context.Background(), args, IO{In: strings.NewReader(""), Out: &out, Err: &errOut}); code != ExitOK {
		t.Fatalf("claude-code %s = %d, stderr %q", strings.Join(args, " "), code, errOut.String())
	}
	return out.String()
}

// pageRows returns each heading of a page with the names of its rows, in page order.
func pageRows(page string) (headings []string, rows map[string][]string) {
	rows = map[string][]string{}
	heading := ""
	for _, line := range strings.Split(page, "\n") {
		switch {
		case line == "" || strings.HasPrefix(line, "usage:"):
		case line[0] != ' ' && strings.ToUpper(line) == line && strings.ContainsAny(line, "ABCDEFGHIJKLMNOPQRSTUVWXYZ"):
			heading = line
			headings = append(headings, heading)
		case heading != "" && strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   "):
			rows[heading] = append(rows[heading], strings.Fields(line)[0])
		case line[0] != ' ':
			heading = "" // notes end the grouped rows
		}
	}
	return headings, rows
}

// positionalRows lists a page's subcommand names: rows outside FLAGS that are not flags.
func positionalRows(page string) []string {
	var names []string
	headings, rows := pageRows(page)
	for _, h := range headings {
		for _, name := range rows[h] {
			if h != flagsGroup && !strings.HasPrefix(name, "-") {
				names = append(names, name)
			}
		}
	}
	return names
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// TestDispatchStreamReportsWriteFailure: a stream whose output cannot be written must not end as a clean run.
func TestDispatchStreamReportsWriteFailure(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	preview := dispatchPreview{Plan: route.RoutePlan{Hops: []route.Hop{{Route: route.Resolved{Agent: route.AgentClaude}}}}}
	df := dispatchFlags{}
	df.rf.format = dispatchStream
	finish := startDispatchStream(context.Background(), failingWriter{}, &df, preview)
	if df.dispatchID == "" {
		t.Fatal("stream did not fix the dispatch id before the run")
	}
	if err := finish(dispatchexec.Result{}); err == nil {
		t.Error("finish returned nil after every write failed")
	}
	df.rf.format = "json"
	if err := startDispatchStream(context.Background(), failingWriter{}, &df, preview)(dispatchexec.Result{}); err != nil {
		t.Errorf("a non-stream format wrote to the stream: %v", err)
	}
}
