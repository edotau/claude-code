package analyze

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	defaultBenchTimeout  = 3 * time.Minute
	defaultVerifyTimeout = 8 * time.Minute
	minCallTimeout       = 30 * time.Second
	stageDeadlineMargin  = 15 * time.Second
)

// benchBinary is one package's compiled test binary and the directory it must run in.
type benchBinary struct {
	ImportPath string
	Dir        string
	Bin        string
}

func benchBinDir(opts BenchOptions) string {
	sum := sha256.Sum256([]byte(opts.Root))
	return filepath.Join(opts.StateDir, "cache", "bench", opts.Suite+"-"+hex.EncodeToString(sum[:])[:8])
}

func invocationTimeout(ctx context.Context, want, fallback time.Duration) time.Duration {
	if want <= 0 {
		want = fallback
	}
	if deadline, ok := ctx.Deadline(); ok {
		want = min(want, time.Until(deadline)-stageDeadlineMargin)
	}
	return max(want, minCallTimeout).Round(time.Second)
}

func listTestPackages(ctx context.Context, root string, pkgs []string) ([]benchBinary, error) {
	format := "{{.ImportPath}}\t{{.Dir}}\t{{len .TestGoFiles}}\t{{len .XTestGoFiles}}"
	res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "go", Args: append([]string{"list", "-f", format}, pkgs...)})
	if err != nil {
		return nil, fmt.Errorf("go list failed: %s", tailProcOutput(res, err))
	}
	var out []benchBinary
	for line := range strings.SplitSeq(strings.TrimSpace(string(res.Stdout)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			continue
		}
		tests, _ := strconv.Atoi(f[2])
		xtests, _ := strconv.Atoi(f[3])
		if tests+xtests > 0 {
			out = append(out, benchBinary{ImportPath: f[0], Dir: f[1]})
		}
	}
	return out, nil
}

func binaryPath(dir, importPath string) string {
	return filepath.Join(dir, strings.ReplaceAll(importPath, "/", "_")+".test")
}

func buildTestBinaries(ctx context.Context, root string, pkgs []string, dir string) (map[string]benchBinary, error) {
	listed, err := listTestPackages(ctx, root, pkgs)
	if err != nil {
		return nil, err
	}
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	out := make(map[string]benchBinary, len(listed))
	for _, b := range listed {
		b.Bin = binaryPath(dir, b.ImportPath)
		args := []string{"test", "-c", "-o", b.Bin, b.ImportPath}
		if res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "go", Args: args}); err != nil {
			return nil, fmt.Errorf("go test -c %s failed: %s", b.ImportPath, tailProcOutput(res, err))
		}
		if _, err := os.Stat(b.Bin); err == nil {
			out[b.ImportPath] = b
		}
	}
	return out, nil
}

func existingTestBinaries(ctx context.Context, root string, pkgs []string, dir string) (map[string]benchBinary, bool) {
	listed, err := listTestPackages(ctx, root, pkgs)
	if err != nil || len(listed) == 0 {
		return nil, false
	}
	out := make(map[string]benchBinary, len(listed))
	for _, b := range listed {
		b.Bin = binaryPath(dir, b.ImportPath)
		if _, err := os.Stat(b.Bin); err == nil {
			out[b.ImportPath] = b
		}
	}
	return out, len(out) > 0
}

func runInterleaved(ctx context.Context, opts BenchOptions, base, head map[string]benchBinary) (BenchRun, error) {
	run := BenchRun{Interleaved: true}
	var baseRaw, headRaw []BenchMetric
	for _, ip := range slices.Sorted(maps.Keys(head)) {
		h := head[ip]
		b, ok := base[ip]
		if !ok {
			run.Interleaved = false
			samples, err := runTestBinary(ctx, opts, h, opts.Count)
			if err != nil {
				return BenchRun{}, err
			}
			headRaw = append(headRaw, samples...)
			continue
		}
		for i := range opts.Count {
			first, second, firstRaw, secondRaw := b, h, &baseRaw, &headRaw
			if i%4 == 1 || i%4 == 2 {
				first, second, firstRaw, secondRaw = h, b, &headRaw, &baseRaw
			}
			if err := appendBinarySample(ctx, opts, first, firstRaw); err != nil {
				return BenchRun{}, err
			}
			if err := appendBinarySample(ctx, opts, second, secondRaw); err != nil {
				return BenchRun{}, err
			}
		}
	}
	run.Head, run.Base = averageBenchMetrics(headRaw), averageBenchMetrics(baseRaw)
	return run, nil
}

func appendBinarySample(ctx context.Context, opts BenchOptions, b benchBinary, dst *[]BenchMetric) error {
	samples, err := runTestBinary(ctx, opts, b, 1)
	*dst = append(*dst, samples...)
	return err
}

func runTestBinary(ctx context.Context, opts BenchOptions, b benchBinary, count int) ([]BenchMetric, error) {
	args := []string{
		"-test.run=^$", "-test.bench=" + cmp.Or(strings.TrimSpace(opts.Filter), "."), "-test.benchmem",
		"-test.count=" + strconv.Itoa(count),
		"-test.timeout=" + invocationTimeout(ctx, opts.Timeout, defaultBenchTimeout).String(),
	}
	if bt := strings.TrimSpace(opts.BenchTime); bt != "" {
		args = append(args, "-test.benchtime="+bt)
	}
	if opts.Short {
		args = append(args, "-test.short")
	}
	res, err := proc.Run(ctx, proc.Spec{Dir: b.Dir, Name: b.Bin, Args: args})
	if err != nil {
		return nil, fmt.Errorf("bench %s failed: %s", b.ImportPath, tailProcOutput(res, err))
	}
	var out []BenchMetric
	for line := range strings.SplitSeq(string(res.Stdout), "\n") {
		if m, ok := parseGoBenchLine(b.ImportPath, strings.TrimSpace(line)); ok {
			out = append(out, m)
		}
	}
	return out, nil
}
