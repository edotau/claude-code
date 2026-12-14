package plan

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/workflow"
)

// PathsFunc resolves plans and drafts directories using caller-supplied vault or environment overrides.
type PathsFunc func(ctx context.Context, repoRoot, plans, drafts string) paths.PlansPaths

// PreflightFunc enriches a plan check report with route preflight findings when the plan has tasks.
type PreflightFunc func(ctx context.Context, rep Report) Report

// ScaffoldIn is the input of `plan new` and the plan.scaffold builtin.
type ScaffoldIn struct {
	Slug      string `json:"slug"`
	Title     string `json:"title"`
	Root      string `json:"root"`
	DraftsDir string `json:"drafts_dir"`
}

// ScaffoldOut names the draft; Created is false when the file was already there and left as it was.
type ScaffoldOut struct {
	Path     string     `json:"path"`
	ID       ids.PlanID `json:"id"`
	Created  bool       `json:"created"`
	Snapshot string     `json:"snapshot,omitempty"`
}

// CheckIn is the input of the plan.check builtin.
type CheckIn struct {
	Path string `json:"path"`
}

type planArchiveIn struct {
	Root     string `json:"root"`
	PlansDir string `json:"plans_dir"`
	Path     string `json:"path"`
	DryRun   bool   `json:"dry_run"`
}

type planArchiveOut struct {
	Archived []ArchiveEntry `json:"archived"`
	Count    int            `json:"count"`
}

// RepoOrCwd returns flagRoot when set, otherwise the enclosing repository root or current working directory.
func RepoOrCwd(flagRoot string) (string, error) {
	if flagRoot != "" {
		return flagRoot, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if root, err := paths.RepoRoot(cwd); err == nil {
		return root, nil
	}
	return cwd, nil
}

// ArchiveTargets archives one plan file when pos has a single path, or every completed plan in the resolved plans dir.
func ArchiveTargets(
	ctx context.Context, pos []string, root, plansDir string, dryRun bool, resolve PathsFunc,
) ([]ArchiveEntry, error) {
	if len(pos) == 1 {
		entry, ok, err := ArchiveSingle(pos[0], dryRun)
		if err != nil || !ok {
			return nil, err
		}
		return []ArchiveEntry{entry}, nil
	}
	repoRoot, err := RepoOrCwd(root)
	if err != nil {
		return nil, err
	}
	resolved := resolve(ctx, repoRoot, plansDir, "")
	return ArchiveCompleted(resolved.Plans, dryRun)
}

// ScaffoldDraft fills the template in Go, so the id, date, snapshot and repository are never typed by a model.
func ScaffoldDraft(ctx context.Context, in ScaffoldIn, resolve PathsFunc) (ScaffoldOut, error) {
	repoRoot, err := RepoOrCwd(in.Root)
	if err != nil {
		return ScaffoldOut{}, err
	}
	template, err := ReadTemplate(paths.ConfigDir())
	if err != nil {
		return ScaffoldOut{}, err
	}
	// Outside a repository there is no commit; the snapshot slot stays and `plan check` reports it.
	sha, _ := proc.Git(ctx, repoRoot, "rev-parse", "--short", "HEAD")
	meta := Meta{Slug: strings.TrimSpace(in.Slug), Title: in.Title, Repo: paths.RepoName(repoRoot),
		Snapshot: strings.TrimSpace(sha), Created: time.Now()}
	text, err := Scaffold(template, meta)
	if err != nil {
		return ScaffoldOut{}, err
	}
	drafts := resolve(ctx, repoRoot, "", in.DraftsDir).Drafts
	out := ScaffoldOut{Path: filepath.Join(drafts, string(meta.ID())+".md"), ID: meta.ID(), Snapshot: meta.Snapshot}
	out.Created, err = Create(out.Path, text)
	return out, err
}

// ShapeFromConfig reads docs/templates/plan.md so template edits update plan checks without rebuilding.
func ShapeFromConfig() (Shape, error) {
	template, err := ReadTemplate(paths.ConfigDir())
	if err != nil {
		return Shape{}, err
	}
	return ShapeOf(template)
}

// trackedFiles lists the files git tracks in the plan's repository; nil when it cannot be read.
func trackedFiles(ctx context.Context, planPath string) map[string]struct{} {
	root := ""
	if abs, err := filepath.Abs(planPath); err == nil {
		root, _ = paths.RepoRoot(filepath.Dir(abs))
	}
	if root == "" {
		var err error
		if root, err = RepoOrCwd(""); err != nil {
			return nil
		}
	}
	out, err := proc.Git(ctx, root, "ls-files", "-z")
	if err != nil {
		return nil
	}
	tracked := map[string]struct{}{}
	for name := range strings.SplitSeq(out, "\x00") {
		if name != "" {
			tracked[name] = struct{}{}
		}
	}
	return tracked
}

// CheckFile reports one plan against the template: its stage, what is open, and each finding with its line.
func CheckFile(ctx context.Context, path string, preflight PreflightFunc) (Report, error) {
	shape, err := ShapeFromConfig()
	if err != nil {
		return Report{}, err
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return Report{}, fmt.Errorf("read plan: %w", err)
	}
	rep := CheckTracked(shape, path, src, trackedFiles(ctx, path))
	if (rep.Stage == StageTasks || rep.Stage == StageReady) && preflight != nil {
		rep = preflight(ctx, rep)
	}
	return rep, nil
}

// RegisterBuiltins binds the plan workflow builtins onto reg using resolve and preflight.
func RegisterBuiltins(reg *workflow.Registry, resolve PathsFunc, preflight PreflightFunc) {
	workflow.RegisterTyped(reg, "plan.archive", "archive completely ticked-off plans into <plans-dir>/archive/",
		func(ctx context.Context, in planArchiveIn) (planArchiveOut, error) {
			var pos []string
			if strings.TrimSpace(in.Path) != "" {
				pos = []string{in.Path}
			}
			entries, err := ArchiveTargets(ctx, pos, in.Root, in.PlansDir, in.DryRun, resolve)
			if err != nil {
				return planArchiveOut{}, err
			}
			entries = workflow.NonNil(entries)
			return planArchiveOut{Archived: entries, Count: len(entries)}, nil
		})
	workflow.RegisterTyped(reg, "plan.scaffold", "create a dated draft from docs/templates/plan.md; an existing draft is kept",
		func(ctx context.Context, in ScaffoldIn) (ScaffoldOut, error) {
			return ScaffoldDraft(ctx, in, resolve)
		})
	workflow.RegisterTyped(reg, "plan.check", "report a plan's workflow stage and findings against the template",
		func(ctx context.Context, in CheckIn) (Report, error) {
			return CheckFile(ctx, in.Path, preflight)
		})
}
