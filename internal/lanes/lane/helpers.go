package lane

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/hook"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/seed"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

func isLinkedWorktree(dest string) bool {
	if !paths.IsFile(filepath.Join(dest, ".git")) {
		return false
	}
	top, _ := paths.CheckoutOf(dest)
	return top != "" && paths.SameFile(top, dest)
}

func isDirectLaneChild(lanesRoot, wtPath string) bool {
	if strings.TrimSpace(lanesRoot) == "" || strings.TrimSpace(wtPath) == "" {
		return false
	}
	return paths.SameFile(filepath.Dir(wtPath), lanesRoot)
}

func (s *Store) runPreCreateHook(ctx context.Context, meta Meta, log io.Writer) {
	env := toHookEnv(s.MainDir, meta)
	res := hook.Run(ctx, s.MainDir, s.MainDir, s.CommonGitDir, hook.PreCreate, env, log)
	if res.Err != nil && log != nil {
		fmt.Fprintf(log, "warning: pre-create hook (%s) failed: %v\n", res.HookPath, res.Err)
	}
}

func (s *Store) provisionWorktree(ctx context.Context, dest, branch, baseOID string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("lane: mkdir lanes root: %w", err)
	}
	refBase := baseOID
	if s.branchExists(ctx, branch) {
		if _, err := s.Git.Write(ctx, "worktree", "add", dest, branch); err != nil {
			return fmt.Errorf("lane: worktree add existing branch %s: %w", branch, err)
		}
		refBase = s.existingBranchBase(ctx, branch, baseOID)
	} else {
		if _, err := s.Git.Write(ctx, "worktree", "add", "-b", branch, dest, baseOID); err != nil {
			return fmt.Errorf("lane: worktree add -b %s: %w", branch, err)
		}
	}
	wtGit := gitx.New(dest)
	if _, err := wtGit.Write(ctx, "update-ref", refs.WorktreeBaseRef, refBase); err != nil {
		s.cleanupPartialWorktree(dest)
		return fmt.Errorf("lane: write base ref: %w", err)
	}
	return nil
}

func (s *Store) existingBranchBase(ctx context.Context, branch, fallback string) string {
	ref := "refs/heads/" + strings.TrimPrefix(branch, "refs/heads/")
	if mb, err := s.Git.MergeBase(ctx, ref, fallback); err == nil && mb != "" {
		return mb
	}
	return fallback
}

func (s *Store) cleanupPartialWorktree(dest string) {
	bgCtx := context.Background()
	_, _ = s.Git.Write(bgCtx, "worktree", "unlock", dest)
	_, _ = s.Git.Write(bgCtx, "worktree", "remove", "--force", dest)
}

func (s *Store) branchExists(ctx context.Context, branch string) bool {
	ref := "refs/heads/" + strings.TrimPrefix(branch, "refs/heads/")
	_, err := s.Git.RevParse(ctx, ref)
	return err == nil
}

func (s *Store) finalizeMetaAndLock(ctx context.Context, dest string, meta *Meta) (err error) {
	defer func() {
		if err != nil {
			s.cleanupPartialWorktree(dest)
		}
	}()
	port, err := seed.AllocatePort(s.MainDir, meta.Name)
	if err != nil {
		return fmt.Errorf("lane: allocate port: %w", err)
	}
	meta.Port = port
	wtGit := gitx.New(dest)
	if base, baseErr := wtGit.RevParse(ctx, refs.WorktreeBaseRef); baseErr == nil && base != "" {
		meta.Base = base
	}
	metaPath, err := wtGit.GitPath(ctx, metaFileName)
	if err != nil {
		return fmt.Errorf("lane: resolve lane.json path: %w", err)
	}
	if err := paths.WriteJSON(metaPath, meta); err != nil {
		return fmt.Errorf("lane: write lane.json: %w", err)
	}
	pst, _ := proc.StartTime(os.Getpid()) // an error leaves pst empty: a PID-only lock
	reason := FormatLockReason(os.Getpid(), time.Now().Unix(), pst, meta.Agent)
	if _, err := s.Git.Write(ctx, "worktree", "lock", "--reason", reason, dest); err != nil {
		if !strings.Contains(err.Error(), "already locked") {
			return fmt.Errorf("lane: lock worktree: %w", err)
		}
	}
	return nil
}

func (s *Store) seedAndPostHook(ctx context.Context, meta Meta, opt CreateOptions) {
	if opt.SyncSeed {
		seed.Seed(ctx, s.MainDir, meta.Path, seed.Options{ExtraPaths: opt.ExtraSeed, Log: opt.Log})
		s.writeReadyMarker(ctx, meta.Path)
	} else {
		asyncOpt := seed.Options{ExtraPaths: slices.Clone(opt.ExtraSeed), Log: io.Discard}
		parallel.Go(func() {
			bgCtx := context.Background()
			seed.Seed(bgCtx, s.MainDir, meta.Path, asyncOpt)
			s.writeReadyMarker(bgCtx, meta.Path)
		}, func(error) {})
	}
	_, _, _ = s.SyncWorkspace(ctx)
	env := toHookEnv(s.MainDir, meta)
	_, _ = hook.RunAsync(meta.Path, s.MainDir, s.CommonGitDir, hook.PostCreate, env, "")
}

func (s *Store) writeReadyMarker(ctx context.Context, laneDir string) {
	readyPath, err := s.ReadyPath(ctx, laneDir)
	if err != nil {
		return
	}
	_ = paths.AtomicWrite(readyPath, []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
}

func toHookEnv(mainDir string, m Meta) hook.Env {
	return hook.Env{
		Name:   m.Name,
		Path:   m.Path,
		Branch: m.Branch,
		Base:   m.Base,
		Agent:  m.Agent,
		Target: m.Target,
		Commit: m.Base,
		Root:   mainDir,
		Port:   m.Port,
	}
}

func (s *Store) loadMeta(ctx context.Context, name, dest, defBranch, defBase string) (Meta, error) {
	wtGit := gitx.New(dest)
	meta, _ := readLaneJSON(ctx, wtGit)
	meta.Name = cmp.Or(meta.Name, name)
	meta.Path = cmp.Or(meta.Path, dest)
	if meta.Branch == "" {
		meta.Branch = cmp.Or(readBranchName(ctx, wtGit), defBranch)
	}
	if base := s.resolveBaseOID(ctx, wtGit, meta.Base, meta.Target); base != "" {
		meta.Base = base
	} else {
		meta.Base = cmp.Or(meta.Base, defBase)
	}
	return meta, nil
}

func (s *Store) enrichEntry(ctx context.Context, e gitx.WorktreeEntry) (Meta, error) {
	name := filepath.Base(e.Path)
	meta, err := s.loadMeta(ctx, name, e.Path, e.Branch, e.Head)
	if err != nil {
		return Meta{}, err
	}
	if meta.Agent == "" && e.Locked {
		if li := ParseLockReason(e.LockReason); li.Managed {
			meta.Agent = li.Agent
		}
	}
	return meta, nil
}

func readLaneJSON(ctx context.Context, wtGit *gitx.Runner) (Meta, error) {
	p, err := wtGit.GitPath(ctx, metaFileName)
	if err != nil {
		return Meta{}, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return Meta{}, err
	}
	var m Meta
	if err := json.Unmarshal(data, &m); err != nil {
		return Meta{}, err
	}
	return m, nil
}

func readBranchName(ctx context.Context, wtGit *gitx.Runner) string {
	out, err := wtGit.Read(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (s *Store) resolveBaseOID(ctx context.Context, wtGit *gitx.Runner, jsonBase, target string) string {
	if base, err := wtGit.RevParse(ctx, refs.WorktreeBaseRef); err == nil && base != "" {
		return base
	}
	if jsonBase != "" {
		return jsonBase
	}
	ref := cmp.Or(strings.TrimSpace(target), s.mainBranchRef(ctx))
	if mb, err := wtGit.MergeBase(ctx, "HEAD", ref); err == nil && mb != "" {
		return mb
	}
	if head, err := wtGit.RevParse(ctx, "HEAD"); err == nil {
		return head
	}
	return ""
}

func (s *Store) mainBranchRef(ctx context.Context) string {
	if out, err := s.Git.Read(ctx, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		if b := strings.TrimSpace(string(out)); b != "" {
			return b
		}
	}
	if oid, err := s.Git.RevParse(ctx, "HEAD"); err == nil && oid != "" {
		return oid
	}
	return "HEAD"
}
