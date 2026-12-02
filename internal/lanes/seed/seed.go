package seed

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/edotau/claude-code/internal/platform/parallel"
)

// defaultConcurrency is the default number of parallel clone workers in Seed.
const defaultConcurrency = 4

// Options configures a worktree Seed operation.
type Options struct {
	ExtraPaths  []string
	Concurrency int
	Log         io.Writer
}

// Result summarizes the outcome of a Seed operation.
type Result struct {
	Copied  []string
	Skipped []string
	Errors  []error
}

// itemOutcome records the result of seeding a single relative path.
type itemOutcome struct {
	rel     string
	copied  bool
	skipped bool
	err     error
}

// Seed resolves IncludePaths and ExtraPaths from mainDir, clones them in parallel, and fixes any cloned venv.
func Seed(ctx context.Context, mainDir, dstDir string, opt Options) Result {
	var res Result
	absMain, absDst, err := resolveDirs(mainDir, dstDir)
	if err != nil {
		res.Errors = append(res.Errors, err)
		return res
	}
	inc, err := IncludePaths(ctx, absMain)
	if err != nil {
		res.Errors = append(res.Errors, err)
	}
	candidates, pathErrs := mergeCandidatePaths(absMain, inc, opt.ExtraPaths)
	res.Errors = append(res.Errors, pathErrs...)
	outcomes := runParallelSeed(ctx, absMain, absDst, candidates, opt)
	collectOutcomes(&res, outcomes)
	return res
}

// resolveDirs returns cleaned absolute paths for mainDir and dstDir.
func resolveDirs(mainDir, dstDir string) (string, string, error) {
	absMain, err := filepath.Abs(mainDir)
	if err != nil {
		return "", "", err
	}
	absDst, err := filepath.Abs(dstDir)
	if err != nil {
		return "", "", err
	}
	return absMain, absDst, nil
}

// mergeCandidatePaths deduplicates and validates include and extra paths.
func mergeCandidatePaths(absMain string, inc, extra []string) ([]string, []error) {
	var valid []string
	var errs []error
	seen := make(map[string]struct{}, len(inc)+len(extra))
	for _, raw := range append(slices.Clone(inc), extra...) {
		if !isSafeRel(raw) {
			errs = append(errs, fmt.Errorf("seed %s: invalid relative path", raw))
			continue
		}
		clean := filepath.Clean(filepath.FromSlash(raw))
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		valid = append(valid, clean)
	}
	return collapseDirs(valid), errs
}

// syncWriter serializes concurrent Write calls to an underlying io.Writer.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// runParallelSeed executes seedOne across candidates using parallel.Map.
func runParallelSeed(ctx context.Context, absMain, absDst string, paths []string, opt Options) []itemOutcome {
	limit := opt.Concurrency
	if limit <= 0 {
		limit = defaultConcurrency
	}
	var log io.Writer
	if opt.Log != nil {
		log = &syncWriter{w: opt.Log}
	}
	outcomes, _ := parallel.Map(ctx, paths, limit, func(cctx context.Context, rel string) (itemOutcome, error) {
		if err := cctx.Err(); err != nil {
			return itemOutcome{rel: rel, err: err}, nil
		}
		return seedOne(absMain, absDst, rel, log), nil
	})
	return outcomes
}

// seedOne clones a single relative path from absMain to absDst and fixes venvs.
func seedOne(absMain, absDst, rel string, log io.Writer) itemOutcome {
	src := filepath.Join(absMain, rel)
	if _, err := os.Lstat(src); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return itemOutcome{rel: rel, skipped: true}
		}
		return itemOutcome{rel: rel, err: fmt.Errorf("seed %s: %w", rel, err)}
	}
	if !safeTreeSymlinks(absMain, src) {
		return itemOutcome{rel: rel, skipped: true, err: fmt.Errorf("seed %s: symlink escapes mainDir", rel)}
	}
	dst := filepath.Join(absDst, rel)
	if _, err := os.Lstat(dst); err == nil {
		return itemOutcome{rel: rel, skipped: true}
	}
	if err := ClonePath(src, dst); err != nil {
		logSeedErr(log, rel, err)
		return itemOutcome{rel: rel, err: fmt.Errorf("seed %s: %w", rel, err)}
	}
	if isVenvPath(dst) {
		if err := FixVenv(absMain, absDst, rel); err != nil {
			logSeedErr(log, rel, err)
			return itemOutcome{rel: rel, copied: true, err: fmt.Errorf("fix venv %s: %w", rel, err)}
		}
	}
	return itemOutcome{rel: rel, copied: true}
}

// isVenvPath reports whether dst is a Python virtualenv directory.
func isVenvPath(dst string) bool {
	info, err := os.Lstat(dst)
	return err == nil && info.IsDir() && isVenvDir(dst)
}

// collectOutcomes aggregates per-item outcomes into Result.
func collectOutcomes(res *Result, outcomes []itemOutcome) {
	for _, o := range outcomes {
		if o.copied {
			res.Copied = append(res.Copied, o.rel)
		}
		if o.skipped {
			res.Skipped = append(res.Skipped, o.rel)
		}
		if o.err != nil {
			res.Errors = append(res.Errors, o.err)
		}
	}
}

// logSeedErr writes a seed warning to log when log is non-nil.
func logSeedErr(log io.Writer, rel string, err error) {
	if log != nil {
		fmt.Fprintf(log, "seed %s: %v\n", rel, err)
	}
}
