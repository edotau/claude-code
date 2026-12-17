package codemode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/workflow"
)

type leaseReq struct {
	writes []string
	reads  []string
}

type leaseWaiter struct {
	req   leaseReq
	ready chan struct{}
}

// leaseTable coordinates starvation-free FIFO RW path and named-mutex leases across concurrent calls on a Hub.
type leaseTable struct {
	mu     sync.Mutex
	active []*leaseReq
	queue  []*leaseWaiter
}

func newLeaseTable() *leaseTable {
	return &leaseTable{}
}

func (lt *leaseTable) acquire(ctx context.Context, req leaseReq) (func(), error) {
	if lt == nil || (len(req.writes) == 0 && len(req.reads) == 0) {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lt.mu.Lock()
	if !lt.conflictsActive(req) && !conflictsWaiters(lt.queue, req) {
		held := &leaseReq{writes: req.writes, reads: req.reads}
		lt.active = append(lt.active, held)
		lt.mu.Unlock()
		return lt.releaseFn(held), nil
	}
	w := &leaseWaiter{req: req, ready: make(chan struct{})}
	lt.queue = append(lt.queue, w)
	lt.mu.Unlock()
	select {
	case <-w.ready:
		return lt.releaseFn(&w.req), nil
	case <-ctx.Done():
		lt.cancelWaiter(w)
		return nil, ctx.Err()
	}
}

func (lt *leaseTable) cancelWaiter(w *leaseWaiter) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if idx := slices.Index(lt.queue, w); idx >= 0 {
		lt.queue = slices.Delete(lt.queue, idx, idx+1)
		lt.wakeLocked()
		return
	}
	if idx := slices.Index(lt.active, &w.req); idx >= 0 {
		lt.active = slices.Delete(lt.active, idx, idx+1)
		lt.wakeLocked()
	}
}

func (lt *leaseTable) releaseFn(held *leaseReq) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			lt.mu.Lock()
			if idx := slices.Index(lt.active, held); idx >= 0 {
				lt.active = slices.Delete(lt.active, idx, idx+1)
				lt.wakeLocked()
			}
			lt.mu.Unlock()
		})
	}
}

func (lt *leaseTable) wakeLocked() {
	kept := lt.queue[:0]
	for _, w := range lt.queue {
		if !lt.conflictsActive(w.req) && !conflictsWaiters(kept, w.req) {
			lt.active = append(lt.active, &w.req)
			close(w.ready)
			continue
		}
		kept = append(kept, w)
	}
	clear(lt.queue[len(kept):])
	lt.queue = kept
}

func (lt *leaseTable) conflictsActive(req leaseReq) bool {
	for _, held := range lt.active {
		if leaseReqsConflict(*held, req) {
			return true
		}
	}
	return false
}

func conflictsWaiters(waiters []*leaseWaiter, req leaseReq) bool {
	for _, w := range waiters {
		if leaseReqsConflict(w.req, req) {
			return true
		}
	}
	return false
}

func leaseReqsConflict(a, b leaseReq) bool {
	if len(a.writes) > 0 && len(b.writes) > 0 && leaseSlicesOverlap(a.writes, b.writes) {
		return true
	}
	if len(a.writes) > 0 && len(b.reads) > 0 && leaseSlicesOverlap(a.writes, b.reads) {
		return true
	}
	return len(b.writes) > 0 && len(a.reads) > 0 && leaseSlicesOverlap(b.writes, a.reads)
}

func leaseSlicesOverlap(a, b []string) bool {
	for _, first := range a {
		for _, second := range b {
			if leaseKeysOverlap(first, second) {
				return true
			}
		}
	}
	return false
}

func leaseKeysOverlap(a, b string) bool {
	aLock := strings.HasPrefix(a, workflow.ExclusiveLockPrefix)
	bLock := strings.HasPrefix(b, workflow.ExclusiveLockPrefix)
	if aLock || bLock {
		return a == b
	}
	return workflow.PathsOverlap(a, b)
}

func normalizeTaskLeases(cwd string, owns, reads, locks []string, writes bool) ([]string, []string) {
	normOwns := normalizeLeaseList(cwd, owns)
	for _, raw := range locks {
		if name := strings.TrimSpace(raw); name != "" {
			key := workflow.ExclusiveLockPrefix + strings.TrimPrefix(name, workflow.ExclusiveLockPrefix)
			if !slices.Contains(normOwns, key) {
				normOwns = append(normOwns, key)
			}
		}
	}
	if writes && !hasNonLockPath(normOwns) {
		normOwns = append(normOwns, ".")
	}
	normReads := normalizeLeaseList(cwd, reads)
	return normOwns, normReads
}

func hasNonLockPath(items []string) bool {
	for _, item := range items {
		if !strings.HasPrefix(item, workflow.ExclusiveLockPrefix) {
			return true
		}
	}
	return false
}

func normalizeLeaseList(cwd string, raw []string) []string {
	var out []string
	for _, item := range raw {
		norm := canonicalRelOrAbs(cwd, item)
		if norm != "" && !slices.Contains(out, norm) {
			out = append(out, norm)
		}
	}
	return out
}

func canonicalRelOrAbs(cwd, raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, workflow.ExclusiveLockPrefix) {
		return p
	}
	if p == "." || p == "./" {
		return "."
	}
	if filepath.IsAbs(p) && cwd != "" {
		if rel, err := filepath.Rel(cwd, p); err == nil && !strings.HasPrefix(rel, "..") {
			p = rel
		}
	}
	return filepath.ToSlash(filepath.Clean(p))
}

func hubLeaseKeys(cwd string, owns, reads []string, readOnly bool) leaseReq {
	base := effectiveCwd(cwd)
	var req leaseReq
	for _, item := range owns {
		if strings.HasPrefix(item, workflow.ExclusiveLockPrefix) {
			req.writes = append(req.writes, item)
			continue
		}
		if !readOnly {
			req.writes = append(req.writes, absoluteLeaseKey(base, item))
		}
	}
	for _, item := range reads {
		req.reads = append(req.reads, absoluteLeaseKey(base, item))
	}
	return req
}

func absoluteLeaseKey(cwd, item string) string {
	if strings.HasPrefix(item, workflow.ExclusiveLockPrefix) {
		return item
	}
	if item == "." || item == "" {
		if cwd != "" {
			return filepath.ToSlash(filepath.Clean(cwd))
		}
		return "."
	}
	if filepath.IsAbs(item) || cwd == "" {
		return filepath.ToSlash(filepath.Clean(item))
	}
	return filepath.ToSlash(filepath.Clean(filepath.Join(cwd, item)))
}

type fileLockSpec struct {
	file string
	mode int
}

var repoRootCache sync.Map

func cachedRepoRootOrDir(base string) string {
	if hit, ok := repoRootCache.Load(base); ok {
		return hit.(string)
	}
	root := filepath.ToSlash(filepath.Clean(paths.RepoRootOrDir(base)))
	repoRootCache.Store(base, root)
	return root
}

func acquireProcessLocks(ctx context.Context, cwd string, writes []string) (func(), error) {
	if len(writes) == 0 {
		return func() {}, nil
	}
	specs := buildProcessLockSpecs(cwd, writes)
	if len(specs) == 0 {
		return func() {}, nil
	}
	held := make([]*os.File, 0, len(specs))
	for _, sp := range specs {
		f, err := flockCtx(ctx, sp.file, sp.mode)
		if err != nil {
			closeLockedFiles(held)
			return nil, err
		}
		held = append(held, f)
	}
	var once sync.Once
	return func() {
		once.Do(func() { closeLockedFiles(held) })
	}, nil
}

func buildProcessLockSpecs(cwd string, writes []string) []fileLockSpec {
	base := effectiveCwd(cwd)
	repoRoot := cachedRepoRootOrDir(base)
	lockDir := filepath.Join(paths.StateDir(), "codemode", "locks")
	var (
		repoExclusive bool
		pathKeys      []string
		namedKeys     []string
	)
	for _, w := range writes {
		if strings.HasPrefix(w, workflow.ExclusiveLockPrefix) {
			namedKeys = append(namedKeys, w)
			continue
		}
		abs := absoluteLeaseKey(base, w)
		if abs == "." || abs == repoRoot || abs == filepath.ToSlash(filepath.Clean(base)) {
			repoExclusive = true
			continue
		}
		pathKeys = append(pathKeys, abs)
	}
	slices.Sort(pathKeys)
	pathKeys = slices.Compact(pathKeys)
	slices.Sort(namedKeys)
	namedKeys = slices.Compact(namedKeys)
	var specs []fileLockSpec
	if repoExclusive {
		specs = append(specs, fileLockSpec{file: lockFilePath(lockDir, "repo", repoRoot), mode: syscall.LOCK_EX})
	} else if len(pathKeys) > 0 {
		specs = append(specs, fileLockSpec{file: lockFilePath(lockDir, "repo", repoRoot), mode: syscall.LOCK_SH})
	}
	for _, p := range pathKeys {
		specs = append(specs, fileLockSpec{file: lockFilePath(lockDir, "path", p), mode: syscall.LOCK_EX})
	}
	for _, k := range namedKeys {
		specs = append(specs, fileLockSpec{file: lockFilePath(lockDir, "lock", k), mode: syscall.LOCK_EX})
	}
	return specs
}

func lockFilePath(dir, prefix, key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(dir, prefix+"-"+hex.EncodeToString(sum[:8])+".lock")
}

func flockCtx(ctx context.Context, path string, mode int) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(filepath.Dir(path), 0o700); mkErr != nil {
			return nil, mkErr
		}
		f, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	}
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return nil, err
		}
		err = syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = f.Close()
			return nil, err
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func closeLockedFiles(files []*os.File) {
	for i := len(files) - 1; i >= 0; i-- {
		_ = syscall.Flock(int(files[i].Fd()), syscall.LOCK_UN)
		_ = files[i].Close()
	}
}
