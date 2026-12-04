package shell_test

import (
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/platform/shell"
)

func TestSplitSegmentsPipelineAndControlOperators(t *testing.T) {
	segs, err := shell.SplitSegments("git status | grep -v vendor && echo done; ls")
	if err != nil {
		t.Fatalf("SplitSegments: %v", err)
	}
	want := []struct {
		words []string
		op    string
		pipe  bool
	}{
		{[]string{"git", "status"}, "|", true},
		{[]string{"grep", "-v", "vendor"}, "&&", true},
		{[]string{"echo", "done"}, ";", false},
		{[]string{"ls"}, "", false},
	}
	if len(segs) != len(want) {
		t.Fatalf("got %d segments; want %d: %+v", len(segs), len(want), segs)
	}
	for i, w := range want {
		if !slices.Equal(segs[i].Words, w.words) || segs[i].Op != w.op || segs[i].HasPipe != w.pipe {
			t.Errorf("segment %d = words %q op %q pipe %v; want %q %q %v",
				i, segs[i].Words, segs[i].Op, segs[i].HasPipe, w.words, w.op, w.pipe)
		}
	}
}

func TestSplitSegmentsExcludesRedirectTargetsFromWords(t *testing.T) {
	tests := []struct {
		cmd     string
		words   []string
		heredoc bool
	}{
		{"ls -la > out.txt 2>&1", []string{"ls", "-la"}, false},
		{"sort < in.txt >> sorted.txt", []string{"sort"}, false},
		{"run &> all.log", []string{"run"}, false},
		{"echo hi >&- tail", []string{"echo", "hi", "tail"}, false},
		{"cat <<EOF", []string{"cat"}, true},
		{"cat <<-'END' extra", []string{"cat", "extra"}, true},
	}
	for _, tc := range tests {
		segs, err := shell.SplitSegments(tc.cmd)
		if err != nil {
			t.Fatalf("SplitSegments(%q): %v", tc.cmd, err)
		}
		if len(segs) != 1 {
			t.Fatalf("SplitSegments(%q) = %d segments; want 1", tc.cmd, len(segs))
		}
		seg := segs[0]
		if !slices.Equal(seg.Words, tc.words) {
			t.Errorf("Words(%q) = %q; want %q", tc.cmd, seg.Words, tc.words)
		}
		if seg.HasHeredoc != tc.heredoc || seg.HasRedirect == tc.heredoc {
			t.Errorf("%q: HasHeredoc=%v HasRedirect=%v; want heredoc=%v", tc.cmd, seg.HasHeredoc, seg.HasRedirect, tc.heredoc)
		}
	}
}

func TestSplitWordsResolvesQuotingAndFlagsSubshells(t *testing.T) {
	words, err := shell.SplitWords(`echo 'a b' "c \"q\" $HOME" e\ f # trailing comment`)
	if err != nil {
		t.Fatalf("SplitWords: %v", err)
	}
	if want := []string{"echo", "a b", `c "q" $HOME`, "e f"}; !slices.Equal(words, want) {
		t.Fatalf("SplitWords = %q; want %q", words, want)
	}

	for _, cmd := range []string{"echo $(whoami)", "echo `date`", "(cd sub && make)"} {
		segs, err := shell.SplitSegments(cmd)
		if err != nil {
			t.Fatalf("SplitSegments(%q): %v", cmd, err)
		}
		if !segs[0].HasSubshell {
			t.Errorf("%q: HasSubshell = false; want true", cmd)
		}
	}
}

func TestSplitSegmentsRejectsUnterminatedQuoting(t *testing.T) {
	for _, cmd := range []string{
		`echo 'open`,
		`echo "open`,
		"echo `open",
		"echo $(open",
		"echo ${open",
		`echo "nested $(open"`,
	} {
		segs, err := shell.SplitSegments(cmd)
		if err == nil {
			t.Errorf("SplitSegments(%q) = %+v, nil; want an unterminated-quote error", cmd, segs)
		}
		if _, err := shell.SplitWords(cmd); err == nil {
			t.Errorf("SplitWords(%q) succeeded; want an error", cmd)
		}
	}
}

func TestQuoteJoinRoundTripsThroughSplitWords(t *testing.T) {
	argv := []string{"", "plain", "has space", "it's", "$HOME", "a;b|c&d", "tab\there", "new\nline", `back\slash`, "*.go"}

	got, err := shell.SplitWords(shell.Join(argv))
	if err != nil {
		t.Fatalf("SplitWords(Join(argv)): %v", err)
	}
	if !slices.Equal(got, argv) {
		t.Fatalf("round trip = %q; want %q", got, argv)
	}
	// Safe tokens stay bare so generated command lines remain readable.
	if got := shell.Quote("internal/platform/shell-test.go"); got != "internal/platform/shell-test.go" {
		t.Fatalf("Quote(safe) = %q; want it unquoted", got)
	}
	if shell.Join(nil) != "" {
		t.Fatal("Join(nil) must be empty")
	}
}

func TestParseWordFileStripsCommentsAndSortsDeterministically(t *testing.T) {
	set := shell.ParseWordFile("rm   # destructive\n\n  curl\n# whole-line comment\nrm\n")

	if want := []string{"curl", "rm"}; !slices.Equal(set.Sorted(), want) {
		t.Fatalf("Sorted = %q; want %q", set.Sorted(), want)
	}
	if !set.Has("curl") || set.Has("# whole-line comment") || set.Has("") {
		t.Fatal("Has reported a comment or blank line as a word")
	}
}
