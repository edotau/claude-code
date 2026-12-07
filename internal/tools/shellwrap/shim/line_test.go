package shim

import (
	"testing"
)

// TestShellLine verifies extraction of the command argument following shell -c/-lc flags.
func TestShellLine(t *testing.T) {
	cases := []struct {
		argv []string
		want string
		ok   bool
	}{
		{[]string{"sh", "-c", "git status"}, "git status", true},
		{[]string{"zsh", "-lc", "go vet ./..."}, "go vet ./...", true},
		{[]string{"bash", "--login", "-c", "ls"}, "ls", true},
		{[]string{"sh", "-c"}, "", false},
		{[]string{"bash", "--rc", "echo hi"}, "", false},
		{[]string{"sh", "script.sh"}, "", false},
	}
	for _, tc := range cases {
		got, ok := shellLine(tc.argv)
		if got != tc.want || ok != tc.ok {
			t.Errorf("shellLine(%v) = (%q, %v), want (%q, %v)", tc.argv, got, ok, tc.want, tc.ok)
		}
	}
}
