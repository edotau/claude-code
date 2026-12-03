package loop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	pkgBase    = "package p\n"
	pkgGood    = "package p\n\nfunc F() int { return 1 }\n"
	pkgNoBuild = "package p\n\nfunc F() int { return \"x\" }\n"
	pkgNoVet   = "package p\n\nimport \"fmt\"\n\nfunc F() string { return fmt.Sprintf(\"%d\", \"x\") }\n"
)

// gateRepo is a repo whose base commit holds module p; setPkg then commits a change the gate sees against that base.
func gateRepo(t *testing.T) (root, base string) {
	t.Helper()
	root = initRepo(t)
	if err := os.MkdirAll(filepath.Join(root, "p"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/g\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setPkg(t, root, pkgBase)
	return root, strings.TrimSpace(gitOut(t, root, "rev-parse", "HEAD"))
}

func setPkg(t *testing.T, root, src string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "p", "p.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "-A")
	runGit(t, root, "commit", "-q", "--allow-empty", "-m", "work")
}

// A failing build or vet is the gate's error and fixing the package clears it; each case has its own repo, in parallel.
func TestSimplifyGateRecordsFailureAndClears(t *testing.T) {
	t.Setenv("GOTOOLCHAIN", "local") // parent-scoped; parallel subtests finish before the cleanup restores it
	for _, c := range []struct{ name, src string }{{"build", pkgNoBuild}, {"vet", pkgNoVet}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, base := gateRepo(t)
			s := simplifyStage{root: root, cwd: root, base: base}
			setPkg(t, root, c.src)
			err := s.gate(context.Background())
			if err == nil || !strings.Contains(err.Error(), "static gate") || !strings.Contains(err.Error(), "exit") {
				t.Fatalf("gate err = %v, want a static gate exit error", err)
			}
			setPkg(t, root, pkgGood)
			if err := s.gate(context.Background()); err != nil {
				t.Fatalf("gate err after fix = %v, want nil", err)
			}
		})
	}
}

// With no Go package in the diff the gate runs nothing and passes.
func TestSimplifyGateNoGoPackage(t *testing.T) {
	root := initRepo(t)
	s := simplifyStage{root: root, cwd: root, base: "HEAD"}
	if err := s.gate(context.Background()); err != nil {
		t.Fatalf("gate err = %v, want nil with nothing touched", err)
	}
}

// recheckSimplify reruns the gate only when the stage failed or wrote before fix rounds.
func TestRecheckSimplify(t *testing.T) {
	t.Setenv("GOTOOLCHAIN", "local") // keeps the gate's go from fetching a toolchain; restored after the subtests
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	stageErr := errors.New("static gate: exit 1")
	for _, c := range []struct {
		name                 string
		src                  string
		ctx                  context.Context
		simp                 *simplifyOut
		rounds               int
		stop                 string
		wantStop             string
		wantFailed, wantGate bool
	}{
		{name: "no stage ran", src: pkgNoBuild, simp: nil, rounds: 2, stop: "clean", wantStop: "clean"},
		{name: "stage wrote, no fix round: not rechecked", src: pkgNoBuild, simp: &simplifyOut{Files: 1}, rounds: 1, stop: "clean", wantStop: "clean"},
		{name: "stage wrote nothing: not rechecked", src: pkgNoBuild, simp: &simplifyOut{}, rounds: 3, stop: "clean", wantStop: "clean"},
		{name: "fix rounds broke the build after a clean stage", src: pkgNoBuild, simp: &simplifyOut{Files: 1}, rounds: 2,
			stop: "clean", wantStop: stopFixerFailed, wantGate: true},
		{name: "fix rounds broke it but the loop already stopped otherwise", src: pkgNoBuild, simp: &simplifyOut{Files: 1}, rounds: 2,
			stop: "handover", wantStop: "handover", wantGate: true},
		{name: "fix rounds left the build green", src: pkgGood, simp: &simplifyOut{Files: 1}, rounds: 2, stop: "clean", wantStop: "clean"},
		{name: "stage's own failure persists", src: pkgNoBuild, simp: &simplifyOut{Files: 1, gateErr: stageErr}, rounds: 3,
			stop: "clean", wantStop: "clean", wantFailed: true, wantGate: true},
		{name: "stage's own failure fixed by a later round", src: pkgGood, simp: &simplifyOut{Files: 1, gateErr: stageErr}, rounds: 2,
			stop: "clean", wantStop: "clean"},
		{name: "cancelled context counts as the stage failing", src: pkgGood, ctx: cancelled,
			simp: &simplifyOut{Files: 1, gateErr: stageErr}, rounds: 1, stop: "clean", wantStop: "clean", wantFailed: true, wantGate: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, base := gateRepo(t)
			setPkg(t, root, c.src)
			if c.ctx == nil {
				c.ctx = context.Background()
			}
			d := &reviewLoop{root: root, cwd: root, base: base, fixer: "claude", simp: c.simp, stats: make([]loopRoundStat, c.rounds)}
			if got := recheckSimplify(c.ctx, d, c.stop); got != c.wantStop {
				t.Errorf("stop = %q, want %q", got, c.wantStop)
			}
			if d.simpFailed != c.wantFailed {
				t.Errorf("simpFailed = %v, want %v", d.simpFailed, c.wantFailed)
			}
			if d.simp != nil && (d.simp.gateErr != nil) != c.wantGate {
				t.Errorf("gateErr = %v, want an error: %v", d.simp.gateErr, c.wantGate)
			}
		})
	}
}
