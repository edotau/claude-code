package lane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
)

const (
	metaFileName  = "lane.json"
	readyFileName = "lane.ready"
	listLimit     = 8
)

// Meta stores per-lane metadata persisted in git-path lane.json.
type Meta struct {
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Branch    string    `json:"branch"`
	Base      string    `json:"base"`
	Agent     string    `json:"agent"`
	Session   string    `json:"session"`
	Target    string    `json:"target"`
	Port      int       `json:"port"`
	Owns      []string  `json:"owns,omitempty"` // repo-relative files or dirs the lane intends to edit
	CreatedAt time.Time `json:"created_at"`
}

// CreateOptions configures Store.Create.
type CreateOptions struct {
	Name      string
	Branch    string
	BaseRef   string
	Agent     string
	Session   string
	Target    string
	Owns      []string
	SyncSeed  bool
	ExtraSeed []string
	Log       io.Writer
}

// Store manages worktree lanes rooted under LanesRoot for MainDir.
type Store struct {
	MainDir      string
	LanesRoot    string
	CommonGitDir string
	Git          *gitx.Runner
}

// OpenStore resolves MainDir, LanesRoot, and CommonGitDir for the repository at dir.
func OpenStore(dir string) (*Store, error) {
	if s, ok := openStoreFast(dir); ok {
		return s, nil
	}
	ctx := context.Background()
	probe := gitx.New(dir)
	commonDir, err := probe.CommonDir(ctx)
	if err != nil {
		return nil, fmt.Errorf("lane: resolve common git dir: %w", err)
	}
	mainDir := resolveMainDir(ctx, dir, commonDir, probe)
	if mainDir == "" {
		return nil, errors.New("lane: unable to resolve main checkout")
	}
	return &Store{
		MainDir:      mainDir,
		LanesRoot:    paths.LaneRoot(mainDir),
		CommonGitDir: commonDir,
		Git:          gitx.New(mainDir),
	}, nil
}

// openStoreFast resolves a standard .git directory or linked worktree without spawning git subprocesses.
func openStoreFast(dir string) (*Store, bool) {
	if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_WORK_TREE") != "" || os.Getenv("GIT_COMMON_DIR") != "" {
		return nil, false
	}
	if _, err := os.Stat(dir); err != nil {
		return nil, false
	}
	_, main := paths.CheckoutOf(dir)
	if main == "" {
		return nil, false
	}
	mainDir := paths.Canon(main)
	gitDir := filepath.Join(mainDir, ".git")
	if st, err := os.Lstat(gitDir); err != nil || !st.IsDir() {
		return nil, false
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "HEAD")); err != nil {
		return nil, false
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "commondir")); !os.IsNotExist(err) {
		return nil, false
	}
	return &Store{
		MainDir:      mainDir,
		LanesRoot:    paths.LaneRoot(mainDir),
		CommonGitDir: gitDir,
		Git:          gitx.New(mainDir),
	}, true
}

func resolveMainDir(ctx context.Context, dir, commonDir string, probe *gitx.Runner) string {
	mainDir := paths.MainCheckout(dir, func(_ string, args ...string) (string, error) {
		out, err := probe.Read(ctx, args...)
		return string(out), err
	})
	if mainDir != "" {
		return paths.Canon(mainDir)
	}
	if filepath.Base(commonDir) == ".git" {
		return paths.Canon(filepath.Dir(commonDir))
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return paths.Canon(abs)
	}
	return ""
}

// Create provisions or resumes a linked worktree lane with zero config.lock and zero global ledger.
func (s *Store) Create(ctx context.Context, opt CreateOptions) (Meta, error) {
	name := strings.TrimSpace(opt.Name)
	if !paths.SafeName(name) {
		return Meta{}, fmt.Errorf("lane: invalid lane name %q", opt.Name)
	}
	baseOID, err := s.Git.RevParse(ctx, cmp.Or(strings.TrimSpace(opt.BaseRef), "HEAD")+"^{commit}")
	if err != nil {
		return Meta{}, fmt.Errorf("lane: resolve base commit: %w", err)
	}
	branch := cmp.Or(strings.TrimSpace(opt.Branch), "worktree-"+name)
	dest := filepath.Join(s.LanesRoot, name)
	if isLinkedWorktree(dest) {
		return s.loadMeta(ctx, name, dest, branch, baseOID)
	}
	meta := Meta{
		Name: name, Path: dest, Branch: branch, Base: baseOID,
		Agent: opt.Agent, Session: opt.Session, Target: opt.Target, Owns: CleanOwns(opt.Owns),
		CreatedAt: time.Now().UTC(),
	}
	s.runPreCreateHook(ctx, meta, opt.Log)
	if err := s.provisionWorktree(ctx, dest, branch, baseOID); err != nil {
		return Meta{}, err
	}
	if err := s.finalizeMetaAndLock(ctx, dest, &meta); err != nil {
		return Meta{}, err
	}
	s.seedAndPostHook(ctx, meta, opt)
	return meta, nil
}

// List returns Meta for all worktrees under s.LanesRoot, enriched in parallel.
func (s *Store) List(ctx context.Context) ([]Meta, error) {
	entries, err := s.Git.WorktreeList(ctx)
	if err != nil {
		return nil, err
	}
	var laneEntries []gitx.WorktreeEntry
	for _, e := range entries {
		if !e.Bare && !e.Prunable && isDirectLaneChild(s.LanesRoot, e.Path) {
			laneEntries = append(laneEntries, e)
		}
	}
	if len(laneEntries) == 0 {
		return nil, nil
	}
	return parallel.Map(ctx, laneEntries, listLimit, func(cctx context.Context, e gitx.WorktreeEntry) (Meta, error) {
		return s.enrichEntry(cctx, e)
	})
}

// ReadyPath returns the absolute git-path to lane.ready for laneDir.
func (s *Store) ReadyPath(ctx context.Context, laneDir string) (string, error) {
	return gitx.New(laneDir).GitPath(ctx, readyFileName)
}
