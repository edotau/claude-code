package workflow_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/workflow"
)

func TestAppendOwnedContextFiltersNonSymbolAndSliceSyntax(t *testing.T) {
	dir := t.TempDir()
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("DB_PASSWORD=hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.json"), []byte(`{"blob":"`+strings.Repeat("x", 10000)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "svc.go"), []byte("package svc\n\nfunc Run() error { return nil }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Non-symbol files (.env, JSON) and slice query expressions (svc.go:1) must not emit raw file contents.
	got := workflow.AppendOwnedContext(context.Background(), stateDir, dir, "Task", []string{".env", "big.json", "svc.go:1"})
	if got != "Task" {
		t.Fatalf("expected non-symbol and slice-syntax owns to be skipped, got %q", got)
	}

	// Literal Go source file emits bounded outline only.
	got = workflow.AppendOwnedContext(context.Background(), stateDir, dir, "Task", []string{".env", "svc.go"})
	if strings.Contains(got, "hunter2") {
		t.Fatalf("secret leaked into owned context: %q", got)
	}
	if !strings.Contains(got, "<owned-context>") || !strings.Contains(got, "svc.go") || !strings.Contains(got, "Run") {
		t.Fatalf("missing Go symbol outline in %q", got)
	}
}
