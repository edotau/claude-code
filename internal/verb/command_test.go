package verb

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// TestSpecDispatch pins how one spec routes words and flags: the level below a subcommand takes mode flags.
func TestSpecDispatch(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	var got string
	rec := func(name string) Handler {
		return func(_ context.Context, args []string, _ IO) int {
			got = name + ":" + strings.Join(args, ",")
			return ExitOK
		}
	}
	verb := Spec{Name: "tool", ValueFlags: []string{"sync"}, Commands: []Command{
		{Name: "stats", Group: "INDEX", Summary: "counts", Run: rec("stats")},
		{Name: "sync", Group: "INDEX", Summary: "refresh", Run: rec("sync"), Alias: "refresh"},
	}}
	modes := verb.Under("agents")
	bare := verb
	bare.Fallback, bare.Bare = rec("bare"), true

	cases := []struct {
		name string
		spec Spec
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
			code := Dispatch(context.Background(), tc.args, IO{Out: &out, Err: &errOut}, tc.spec)
			if code != tc.code || got != tc.want {
				t.Errorf("dispatch(%q) = %d ran %q, want %d ran %q", tc.args, code, got, tc.code, tc.want)
			}
		})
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
