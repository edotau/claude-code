package cli

import (
	"testing"
)

func scmOpts(state, title, bodyFile, sha string) *opts {
	return &opts{state: &state, title: &title, bodyFile: &bodyFile, sha: &sha}
}

// Guards C2: checkArgs rejects bad state, missing title, wrong PR id count, missing body and ambiguous checks target.
func TestCheckArgs(t *testing.T) {
	for _, tc := range []struct {
		name, verb string
		pos        []string
		o          *opts
		wantErr    bool
	}{
		{"list open", "list", nil, scmOpts("open", "", "", ""), false},
		{"list merged", "list", nil, scmOpts("merged", "", "", ""), false},
		{"list bad state", "list", nil, scmOpts("closed", "", "", ""), true},
		{"view one id", "view", []string{"7"}, scmOpts("open", "", "", ""), false},
		{"view no id", "view", nil, scmOpts("open", "", "", ""), true},
		{"diff two ids", "diff", []string{"1", "2"}, scmOpts("open", "", "", ""), true},
		{"create with title", "create", nil, scmOpts("open", "t", "", ""), false},
		{"create without title", "create", nil, scmOpts("open", "", "", ""), true},
		{"comment with body", "comment", []string{"7"}, scmOpts("open", "", "b.md", ""), false},
		{"comment without body", "comment", []string{"7"}, scmOpts("open", "", "", ""), true},
		{"checks by id", "checks", []string{"7"}, scmOpts("open", "", "", ""), false},
		{"checks by sha", "checks", nil, scmOpts("open", "", "", "abc123"), false},
		{"checks neither", "checks", nil, scmOpts("open", "", "", ""), true},
		{"checks both", "checks", []string{"7"}, scmOpts("open", "", "", "abc123"), true},
		{"checks two ids", "checks", []string{"7", "8"}, scmOpts("open", "", "", ""), true},
		{"unknown verb", "merge", nil, scmOpts("open", "", "", ""), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkArgs(tc.verb, tc.pos, tc.o); (got != "") != tc.wantErr {
				t.Errorf("checkArgs(%q, %v) = %q, wantErr %v", tc.verb, tc.pos, got, tc.wantErr)
			}
		})
	}
}

// Guards C2: the PR-id and checks-target helpers hold the same rules when called alone.
func TestCheckPRAndChecksArgs(t *testing.T) {
	if checkPRArgs("view", []string{"1"}, "") != "" || checkPRArgs("view", nil, "") == "" ||
		checkPRArgs("comment", []string{"1"}, "") == "" || checkPRArgs("comment", []string{"1"}, "f") != "" {
		t.Error("checkPRArgs: wrong verdict")
	}
	if checkChecksArgs([]string{"1"}, "") != "" || checkChecksArgs(nil, "s") != "" ||
		checkChecksArgs(nil, "") == "" || checkChecksArgs([]string{"1"}, "s") == "" {
		t.Error("checkChecksArgs: wrong verdict")
	}
}

// Guards C2: cmdScm exits 2 on an unknown verb or unknown `pr` command without touching the network.
func TestCmdScmUnknownVerb(t *testing.T) {
	for _, args := range [][]string{{"merge"}, {"pr", "merge"}} {
		if got := cmdScm(args); got != 2 {
			t.Errorf("cmdScm(%v) = %d, want 2", args, got)
		}
	}
}
