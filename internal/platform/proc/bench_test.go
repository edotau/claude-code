package proc_test

import (
	"runtime"
	"testing"

	"github.com/edotau/claude-code/internal/platform/proc"
)

func BenchmarkScrubEnv(b *testing.B) {
	parent := []string{
		"HOME=/home/dev", "USER=dev", "SHELL=/bin/sh", "PATH=/usr/local/bin:/usr/bin:/bin",
		"PWD=/work/repo", "OLDPWD=/work", "LANG=en_US.UTF-8", "LC_ALL=C", "TMPDIR=/tmp",
		"TERM=xterm-256color", "COLORTERM=truecolor", "EDITOR=vi", "PAGER=less", "LESS=-R",
		"GOPATH=/home/dev/go", "GOCACHE=/tmp/go-build", "GOFLAGS=-mod=readonly", "CGO_ENABLED=1",
		"XDG_CONFIG_HOME=/home/dev/.config", "XDG_CACHE_HOME=/home/dev/.cache", "TZ=UTC",
		"GIT_DIR=.git", "GIT_WORK_TREE=/work/repo", "GIT_PAGER=less", "GIT_OPTIONAL_LOCKS=0",
		"COLUMNS=120", "LINES=40", "SHLVL=1", "TERM_PROGRAM=terminal", "PWD=/work/repo/subdir",
	}
	b.Run("Overrides", func(b *testing.B) {
		rules := proc.EnvRules{DropNames: []string{"GOFLAGS", "GOCACHE"}}
		b.ReportAllocs()
		for b.Loop() {
			env := proc.ScrubEnv(parent, rules)
			runtime.KeepAlive(append(env, "GOFLAGS=-mod=vendor", "GOCACHE=/tmp/build"))
		}
	})
	b.Run("PrefixesAndKeeps", func(b *testing.B) {
		rules := proc.EnvRules{
			DropNames:    []string{"PWD", "OLDPWD"},
			DropPrefixes: []string{"GIT_", "XDG_"},
			KeepNames:    []string{"GIT_PAGER", "PWD"},
		}
		b.ReportAllocs()
		for b.Loop() {
			proc.ScrubEnv(parent, rules)
		}
	})
}
