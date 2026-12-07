package install_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/ops/install"
)

// indexSteps picks the index steps out of an Apply result, by name.
func indexSteps(steps []install.Step) map[string]install.Step {
	out := map[string]install.Step{}
	for _, s := range steps {
		if s.Kind == install.KindIndex {
			out[s.Name] = s
		}
	}
	return out
}

func TestApplyBuildsRecallIndexesOnceThenLeavesThemAlone(t *testing.T) {
	opts := install.Options{Root: t.TempDir(), BinDir: t.TempDir(), ConfigDir: t.TempDir(), SeedContent: []byte("{}\n")}
	note := filepath.Join(opts.ConfigDir, "memory", "notes", "widget-cache.md")
	text := "---\nname: widget-cache\ndescription: Flush before a resize\nmetadata:\n  type: project\n---\n\n- Flush first.\n"
	for path, body := range map[string]string{note: text, filepath.Join(opts.Root, "CLAUDE.md"): "# Rules\n\nBe exact.\n"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first := indexSteps(install.Apply(t.Context(), opts))
	if first["codegraph"].Status != install.Installed || first["memory"].Status != install.Installed || first["guidance"].Status != install.Installed {
		t.Fatalf("first Apply index steps = %+v, want all three installed", first)
	}
	for _, rel := range []string{"state/memory/memory.db", "memory/MEMORY.md", "state/instruction/guidance.db"} {
		if _, err := os.Stat(filepath.Join(opts.ConfigDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("after install: %v", err)
		}
	}
	if _, err := os.Stat(first["codegraph"].Path); err != nil {
		t.Fatalf("codegraph note missing after install: %v", err)
	}
	second := indexSteps(install.Apply(t.Context(), opts))
	if second["codegraph"].Status != install.Unchanged || second["memory"].Status != install.Unchanged || second["guidance"].Status != install.Unchanged {
		t.Fatalf("second Apply index steps = %+v, want all three unchanged", second)
	}
	if err := os.WriteFile(note, []byte(text+"- And then resize.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	third := indexSteps(install.Apply(t.Context(), opts))
	if third["codegraph"].Status != install.Unchanged || third["memory"].Status != install.Installed || third["guidance"].Status != install.Unchanged {
		t.Fatalf("Apply after a note changed = %+v, want memory installed and codegraph/guidance unchanged", third)
	}
}

func TestApplyOnAMachineWithNoMemoryYetCreatesAnEmptyBank(t *testing.T) {
	opts := install.Options{Root: t.TempDir(), BinDir: t.TempDir(), ConfigDir: t.TempDir(), SeedContent: []byte("{}\n")}
	steps := indexSteps(install.Apply(t.Context(), opts))
	if steps["codegraph"].Status == install.Failed || steps["memory"].Status == install.Failed || steps["guidance"].Status == install.Failed {
		t.Fatalf("index steps on a fresh machine = %+v, want none failed", steps)
	}
	for _, rel := range []string{
		"state/memory/memory.db", "memory/MEMORY.md",
		"memory/feedback", "memory/notes", "memory/reports", "memory/techdebt",
		"memory/handoffs", "memory/codegraph", "memory/archive",
		"memory/activeContext.md", "memory/progress.md", "memory/decisionLog.md",
	} {
		if _, err := os.Stat(filepath.Join(opts.ConfigDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("fresh install missing %s: %v", rel, err)
		}
	}
	second := indexSteps(install.Apply(t.Context(), opts))
	if second["memory"].Status != install.Unchanged {
		t.Fatalf("second Apply memory status = %+v, want unchanged", second["memory"])
	}
}
