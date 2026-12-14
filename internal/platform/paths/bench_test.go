package paths_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/paths"
)

func BenchmarkResolvePlans(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	b.Setenv("PLANS_DIR", "")
	b.Setenv("PLAN_DRAFTS_DIR", "")
	root := b.TempDir()
	git := filepath.Join(root, ".git")
	if err := os.Mkdir(git, 0o755); err != nil {
		b.Fatal(err)
	}
	config := []byte("[remote \"origin\"]\n\turl = git@devhost:team/widget.git\n")
	if err := os.WriteFile(filepath.Join(git, "config"), config, 0o600); err != nil {
		b.Fatal(err)
	}
	b.Run("Default", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			paths.ResolvePlans(root, "", "", nil)
		}
	})
	b.Run("Overrides", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			paths.ResolvePlans(root, "plans", "drafts", nil)
		}
	})
}

func BenchmarkNativeBinary(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	shim, vendor := b.TempDir(), b.TempDir()
	b.Setenv("PATH", strings.Join([]string{shim, vendor}, string(os.PathListSeparator)))
	if err := os.WriteFile(filepath.Join(shim, "tool"), []byte("#!/bin/sh\n"+paths.ShimExec+"run\n"), 0o755); err != nil {
		b.Fatal(err)
	}
	want := filepath.Join(vendor, "tool")
	if err := os.WriteFile(want, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if got := paths.NativeBinary("tool"); got != want {
			b.Fatalf("NativeBinary = %q, want %q", got, want)
		}
	}
}

func BenchmarkConfigDir(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	b.ReportAllocs()
	for b.Loop() {
		paths.ConfigDir()
	}
}

func BenchmarkStateDir(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	b.ReportAllocs()
	for b.Loop() {
		paths.StateDir()
	}
}
