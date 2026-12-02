package safety

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/hooks/core"
)

// suppressCase is one edit call, its verdict and a substring the message must carry.
type suppressCase struct {
	name  string
	tool  string
	input map[string]any
	agent string
	want  core.Decision
	text  string
}

// Added suppression lines allow with a note in every session; untouched ones and prose pass.
func TestSuppressVerdictTable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	old := filepath.Join(dir, "old.py")
	if err := os.WriteFile(old, []byte("a = 1  # noqa: E501\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := append(suppressEditCases(dir, old), suppressMarkerCases(dir)...)
	for _, c := range cases {
		doc := map[string]any{"tool_name": c.tool, "cwd": dir, "tool_input": c.input}
		if c.agent != "" {
			doc["agent_id"] = c.agent
		}
		payload, _ := json.Marshal(doc)
		got, msg := safetyScanDecision(t, bytes.NewReader(payload))
		if got != c.want || !strings.Contains(msg, c.text) {
			t.Errorf("%s: got %v %q, want %v containing %q", c.name, got, msg, c.want, c.text)
		}
	}
}

// suppressEditCases are the Edit, Write, notebook and prose rows.
func suppressEditCases(dir, old string) []suppressCase {
	edit := func(path, oldS, newS string) map[string]any {
		return map[string]any{"file_path": path, "old_string": oldS, "new_string": newS}
	}
	return []suppressCase{
		{"edit adds noqa, main allows", "Edit", edit(old, "x = 1", "x = 1  # noqa: E501 # long url"), "", core.Allow, ""},
		{"edit adds noqa, agent allows", "Edit", edit(old, "x = 1", "x = 1  # noqa: E501"), "a1", core.Allow, ""},
		{"main without reason", "Edit", edit(old, "x", "y: int  # type: ignore[attr-defined]"), "", core.Allow, ""},
		{"kept existing marker passes", "Edit", edit(old, "a = 1  # noqa: E501\nb", "a = 1  # noqa: E501\nc"), "a1", core.Allow, ""},
		{"write nolint allows", "Write", map[string]any{"file_path": filepath.Join(dir, "a.go"),
			"content": "f() //nolint:errcheck\n"}, "a1", core.Allow, ""},
		{"write over file keeps marker", "Write", map[string]any{"file_path": old, "content": "a = 1  # noqa: E501\nb = 2\n"},
			"a1", core.Allow, ""},
		{"marker in a string passes", "Write", map[string]any{"file_path": filepath.Join(dir, "s.py"),
			"content": "m = \"# noqa\"\nk = '# noqa'\nn = 1  // nolinting\n"}, "a1", core.Allow, ""},
		{"marker after a quote char allows", "Write", map[string]any{"file_path": filepath.Join(dir, "q.py"),
			"content": "x = '\"'  # noqa\n"}, "a1", core.Allow, ""},
		{"notebook_path allows", "NotebookEdit", map[string]any{"notebook_path": filepath.Join(dir, "n.ipynb"),
			"new_source": "x = 1  # type: ignore"}, "a1", core.Allow, ""},
		{"markdown prose passes", "Write", map[string]any{"file_path": filepath.Join(dir, "n.md"),
			"content": "use # noqa sparingly\n"}, "a1", core.Allow, ""},
	}
}

// suppressMarkerCases are one row per added marker, and an .ipynb Write whose code cell carries one.
func suppressMarkerCases(dir string) []suppressCase {
	write := func(name, content string) map[string]any {
		return map[string]any{"file_path": filepath.Join(dir, name), "content": content}
	}
	return []suppressCase{
		{"nosec allows", "Write", write("sec.go", "x := f() // #nosec G104\n"), "a1", core.Allow, ""},
		{"bandit nosec allows", "Write", write("sec.py", "import os  # nosec\n"), "a1", core.Allow, ""},
		{"nosemgrep allows", "Write", write("sg.go", "f() // nosemgrep: rule-id\n"), "a1", core.Allow, ""},
		{"noinspection allows", "Write", write("i.js", "//noinspection JSUnresolvedVariable\nx()\n"), "a1", core.Allow, ""},
		{"SuppressWarnings annotation allows", "Write", write("J.java", "@SuppressWarnings(\"unchecked\")\nvoid f() {}\n"),
			"a1", core.Allow, ""},
		{"pragma diagnostic ignored allows", "Write", write("p.c", "#pragma GCC diagnostic ignored \"-Wunused\"\n"),
			"a1", core.Allow, ""},
		{"pragma warning disable allows", "Write", write("m.cpp", "#pragma warning(disable)\n"), "a1", core.Allow, ""},
		{"pyre-ignore allows", "Write", write("t.py", "x = f()  # pyre-ignore[16]\n"), "a1", core.Allow, ""},
		{"pyre-fixme allows", "Write", write("t2.py", "x = f()  # pyre-fixme\n"), "a1", core.Allow, ""},
		{"ipynb write code cell allows", "Write", write("n2.ipynb",
			`{"cells":[{"cell_type":"code","source":["x = 1  # type: ignore"]}]}`), "a1", core.Allow, ""},
	}
}
