// Package adapter is the thin integration layer between lanes and the agent harnesses.
package adapter

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/sweep"
	"github.com/edotau/claude-code/internal/platform/paths"
)

const createRetries = 3

// CreateInput is the WorktreeCreate payload.
type CreateInput struct {
	Name, Branch, WorktreePath, CWD, SessionID, BaseRef string
	Owns                                                []string
}

// CreateOutput is what WorktreeCreate reports back to the harness.
type CreateOutput struct {
	Path, Branch string
	Port         int
	Meta         lane.Meta
}

// openStore opens the store at the first directory that holds a repository.
func openStore(dirs ...string) (*lane.Store, error) {
	var first error
	for _, d := range dirs {
		if d == "" {
			continue
		}
		s, err := lane.OpenStore(d)
		if err == nil {
			return s, nil
		}
		if first == nil {
			first = err
		}
	}
	if first == nil {
		first = errors.New("adapter: no directory to open a lane store")
	}
	return nil, first
}

func randSuffix() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func defaultLaneName(in CreateInput) string {
	if name := strings.TrimSpace(in.Name); name != "" {
		return name
	}
	if wt := strings.TrimSpace(in.WorktreePath); wt != "" {
		if base := filepath.Base(filepath.Clean(wt)); base != "." && base != string(filepath.Separator) {
			return base
		}
	}
	return "lane-" + randSuffix()
}

// HandleCreate provisions a lane and runs CoW seeding synchronously so files exist before CLI exit.
func HandleCreate(ctx context.Context, in CreateInput, log io.Writer) (CreateOutput, error) {
	name := defaultLaneName(in)
	store, err := openStore(in.CWD, paths.ConfigDir())
	if err != nil {
		return CreateOutput{}, err
	}
	opt := lane.CreateOptions{
		Name: name, Branch: in.Branch, BaseRef: in.BaseRef,
		Session: in.SessionID, Owns: in.Owns, SyncSeed: true, Log: log,
	}
	meta, err := store.Create(ctx, opt)
	for try := 0; try < createRetries && err != nil && ctx.Err() == nil; try++ {
		if log != nil {
			fmt.Fprintf(log, "lane-create: %v; taking a unique name\n", err)
		}
		opt.Name, opt.Branch = name+"-"+randSuffix(), "" // R38: an overlap takes a unique name
		meta, err = store.Create(ctx, opt)
	}
	if err != nil {
		return CreateOutput{}, err
	}
	return CreateOutput{Path: meta.Path, Branch: meta.Branch, Port: meta.Port, Meta: meta}, nil
}

// RemoveInput is the WorktreeRemove payload.
type RemoveInput struct {
	WorktreePath, CWD   string
	Force, DeleteBranch bool
	IsInUse             func(string) (string, error)
}

// HandleRemove sweeps only the named lane, releasing self or stale managed locks only after safety checks pass.
func HandleRemove(ctx context.Context, in RemoveInput) (sweep.SweepResult, error) {
	store, err := openStore(in.CWD, in.WorktreePath, paths.ConfigDir())
	if err != nil {
		return sweep.SweepResult{}, err
	}
	rw := refs.NewWriter(store.MainDir)
	defer func() { _ = rw.Close() }()
	return sweep.Sweep(ctx, rw, sweep.SweepOptions{
		MainDir: store.MainDir, LanesRoot: store.LanesRoot, CommonGitDir: store.CommonGitDir,
		TargetRef: mainRef(ctx, store), Force: in.Force, DeleteBranches: in.DeleteBranch,
		CallerPID: os.Getpid(),
		OnlyNames: []string{filepath.Base(filepath.Clean(in.WorktreePath))}, IsInUse: in.IsInUse,
	})
}

func mainRef(ctx context.Context, s *lane.Store) string {
	if out, err := s.Git.Read(ctx, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		if b := strings.TrimSpace(string(out)); b != "" {
			return b
		}
	}
	return "HEAD"
}

// DeleteLandedBranches deletes (CAS on tip) each branch that is an ancestor of HEAD and no worktree has checked out,
// returning the deleted names; update-ref -d skips git's checked-out guard, so the worktree list is read per branch.
func DeleteLandedBranches(ctx context.Context, mainDir string, branches []string) []string {
	g := gitx.New(mainDir)
	var deleted []string
	for _, b := range branches {
		oid, err := g.RevParse(ctx, "refs/heads/"+b)
		if err != nil || oid == "" {
			continue
		}
		if ok, err := g.IsAncestor(ctx, oid, "HEAD"); err != nil || !ok {
			continue
		}
		if checkedOut(ctx, g, b) {
			continue
		}
		if _, err := g.Write(ctx, "update-ref", "-d", "refs/heads/"+b, oid); err != nil {
			continue
		}
		// Git has no lock against checkout: a worktree that switched to b during the delete gets its ref back.
		if checkedOut(ctx, g, b) {
			_, _ = g.Write(ctx, "update-ref", "refs/heads/"+b, oid, strings.Repeat("0", len(oid)))
			continue
		}
		deleted = append(deleted, b)
	}
	return deleted
}

// checkedOut reports whether any worktree has branch b as HEAD; an unreadable worktree list counts as checked out.
func checkedOut(ctx context.Context, g *gitx.Runner, b string) bool {
	entries, err := g.WorktreeList(ctx)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(entries, func(e gitx.WorktreeEntry) bool { return e.Branch == b })
}
