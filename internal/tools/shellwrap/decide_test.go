package shellwrap

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDecideWrapsOnlyEligibleCommands(t *testing.T) {
	for _, tc := range []struct {
		line string
		want string
		rule RuleID
	}{
		{"git grep needle", "", "git.caller-pattern"},
		{"grep -rn needle .", "", "grep.caller-pattern"},
		{"grep --line-number needle file", "", "grep.caller-pattern"},
		{"git status && grep -n needle file", "", "grep.caller-pattern"},
		{"git status --porcelain", "", "any.machine-flag"},
		{"go test -v ./...", "", "go.test-verbose"},
		{"git status", "rtk git status", ""},
		{"go build ./...", "rtk go build ./...", ""},
		{"go test ./...", "rtk go test ./...", ""},
		{"grep needle file", "rtk grep needle file", ""},
		{"git status && go build ./...", "rtk git status && rtk go build ./...", ""},
	} {
		t.Run(tc.line, func(t *testing.T) {
			got := Decide(Call{Line: tc.line})
			verdict, reason := VerdictWrapped, ReasonCode("")
			if tc.want == "" {
				verdict, reason = VerdictRaw, ReasonRule
			}
			if got.Line != tc.want || got.Verdict != verdict || got.Reason != reason || got.Rule != tc.rule {
				t.Fatalf("Decide(%q) = %+v; want line %q, verdict %s, reason %s, rule %s",
					tc.line, got, tc.want, verdict, reason, tc.rule)
			}
		})
	}
}

func TestDecideCodeMode(t *testing.T) {
	for _, mode := range []string{"on", "only"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("CODEMODE", mode)
			on := CodeModeOn(os.Getenv("CODEMODE"))
			if !on {
				t.Fatal("CODEMODE must disable wrapping")
			}
			for _, tc := range []struct {
				line string
				want string
			}{
				{"git status && go build ./... && grep needle file", ""},
				{"rtk git status && rtk go build ./... && rtk grep needle file", "git status && go build ./... && grep needle file"},
				{"rtk bypass git status", "git status"},
				{"rtk gain", ""},
			} {
				got := Decide(Call{Line: tc.line, CodeMode: on})
				verdict := VerdictRaw
				if tc.want != "" {
					verdict = VerdictStripped
				}
				if got.Line != tc.want || got.Verdict != verdict || got.Reason != ReasonCodeMode {
					t.Errorf("Decide(%q) = %+v; want %s %q", tc.line, got, verdict, tc.want)
				}
			}
		})
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"empty", nil, false},
		{"codemode", map[string]string{"CODEMODE": "on"}, true},
		{"claude", map[string]string{"CLAUDE_CODE_EXPERIMENTAL_CODE_MODE": "on"}, true},
		{"opencode", map[string]string{"OPENCODE_FLAGS": "foo,full_codemode,bar"}, true},
		{"opencode_other", map[string]string{"OPENCODE_FLAGS": "other_flag"}, false},
	} {
		if got := EnvCodeModeOn(func(k string) string { return tc.env[k] }); got != tc.want {
			t.Errorf("EnvCodeModeOn(%s) = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestDecisionLogContainsOptionNamesNotValues(t *testing.T) {
	const secret = "opaque-hook-fixture-445566"
	args := []string{"-uuser:" + secret, "-H" + secret, "--header=" + secret, "--user", secret,
		"http://devhost/" + secret, "--", "--ignored=" + secret}
	want := []string{"-u", "-H", "--header", "--user"}
	if got := logFlags(args); !reflect.DeepEqual(got, want) {
		t.Fatalf("logFlags = %q; want only %q", got, want)
	}
	path := filepath.Join(t.TempDir(), "decisions.jsonl")
	d := NewDecision("curl", args, VerdictRaw, ReasonNoMatch, "")
	if err := AppendDecision(path, d); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{secret, "user:", "http://devhost", "--ignored"} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("decision log leaked an argument value or post-terminator flag")
		}
	}
	var got Decision
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Flags, want) || got.Argc != len(args) || got.Schema != decisionSchema {
		t.Fatalf("logged decision = %+v; want flags %q and argc %d", got, want, len(args))
	}
	if strings.Count(string(raw), "\n") != 1 {
		t.Fatal("one decision must occupy exactly one JSONL record")
	}
}
