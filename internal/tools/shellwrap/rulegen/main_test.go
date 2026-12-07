package main

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunGeneratesFormattedTable verifies YAML rule loading, compilation, and valid Go output.
func TestRunGeneratesFormattedTable(t *testing.T) {
	inDir := t.TempDir()
	outPath := filepath.Join(t.TempDir(), "table_gen.go")

	anyYAML := `schema: 1
tool: any
rules:
  - id: any.raw
    action: keep
    reason: raw output requested
    description: keep calls with raw flag
    match:
      any_flags: ["--raw"]
`
	toolYAML := `schema: 1
tool: mytool
long_single_dash: true
rules:
  - id: mytool.status
    action: wrap
    description: compact status output
    match:
      subcommand: ["status"]
`
	writeTestFile(t, filepath.Join(inDir, "any.yaml"), anyYAML)
	writeTestFile(t, filepath.Join(inDir, "mytool.yaml"), toolYAML)

	if err := run(inDir, outPath); err != nil {
		t.Fatalf("run: %v", err)
	}
	src, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read generated file: %v", err)
	}
	file, err := parser.ParseFile(token.NewFileSet(), outPath, src, 0)
	if err != nil {
		t.Fatalf("parse generated Go: %v\n%s", err, src)
	}
	if file.Name.Name != "shellwrap" {
		t.Fatalf("package = %q, want shellwrap", file.Name.Name)
	}
	text := string(src)
	for _, want := range []string{`"any.raw"`, `"mytool.status"`, `Pipe: "none"`, "longSingleDash: true", `shimTools = []Tool{"mytool"}`} {
		if !strings.Contains(text, want) {
			t.Errorf("generated source missing %q", want)
		}
	}
}

// TestLoadAllRejectsInvalidRules checks schema, stem, duplicate, and action validation errors.
func TestLoadAllRejectsInvalidRules(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
	}{
		{
			name:  "wrong schema",
			files: map[string]string{"foo.yaml": "schema: 2\ntool: foo\n"},
		},
		{
			name:  "tool stem mismatch",
			files: map[string]string{"foo.yaml": "schema: 1\ntool: bar\n"},
		},
		{
			name:  "keep without reason",
			files: map[string]string{"foo.yaml": "schema: 1\ntool: foo\nrules:\n  - id: foo.keep\n    action: keep\n    description: d\n"},
		},
		{
			name:  "any wrap without command",
			files: map[string]string{"any.yaml": "schema: 1\ntool: any\nrules:\n  - id: any.wrap\n    action: wrap\n    description: d\n"},
		},
		{
			name:  "duplicate rule id",
			files: map[string]string{"foo.yaml": "schema: 1\ntool: foo\nrules:\n  - id: foo.dup\n    action: wrap\n    description: a\n  - id: foo.dup\n    action: wrap\n    description: b\n"},
		},
		{
			name:  "unknown yaml field",
			files: map[string]string{"foo.yaml": "schema: 1\ntool: foo\nextra: true\n"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range tc.files {
				writeTestFile(t, filepath.Join(dir, name), body)
			}
			if _, err := loadAll(dir); err == nil {
				t.Fatalf("loadAll(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
