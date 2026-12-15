package analyze

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// goBenchDriver implements BenchDriver for Go packages using `go test -bench` and `go build/vet/test`.
type goBenchDriver struct{}

func (goBenchDriver) Lang() BenchLang { return LangGo }

func (goBenchDriver) Detect(root string, targets []string) bool {
	if langFromTargets(targets) == LangGo {
		return true
	}
	_, err := os.Stat(filepath.Join(root, "go.mod"))
	return err == nil
}

func (goBenchDriver) RunBench(ctx context.Context, root string, opts BenchOptions) (BenchRun, error) {
	pkgs, err := goBenchTargets(root, opts.Targets)
	if err != nil {
		return BenchRun{}, err
	}
	dir := benchBinDir(opts)
	baseDir := filepath.Join(dir, "base")
	if opts.buildsBase() {
		if _, err := buildTestBinaries(ctx, root, pkgs, baseDir); err != nil {
			return BenchRun{}, err
		}
		one := opts
		one.Count = 1
		head, err := runGoBench(ctx, root, pkgs, one)
		return BenchRun{Targets: pkgs, Head: head, BaseBinDir: baseDir}, err
	}
	if len(opts.BaselineMetrics) == 0 {
		_ = os.RemoveAll(baseDir)
	} else if base, ok := existingTestBinaries(ctx, root, pkgs, baseDir); ok {
		head, err := buildTestBinaries(ctx, root, pkgs, filepath.Join(dir, "head"))
		if err != nil {
			return BenchRun{}, err
		}
		run, err := runInterleaved(ctx, opts, base, head)
		run.Targets, run.BaseBinDir = pkgs, baseDir
		return run, err
	}
	head, err := runGoBench(ctx, root, pkgs, opts)
	return BenchRun{Targets: pkgs, Head: head}, err
}

func goBenchTargets(root string, targets []string) ([]string, error) {
	if len(targets) > 0 {
		return targets, nil
	}
	pkgs, err := discoverGoBenchPkgs(root)
	if err != nil {
		return nil, err
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("analyze.bench: no Benchmark* functions found under %s", root)
	}
	return pkgs, nil
}

func runGoBench(ctx context.Context, root string, pkgs []string, opts BenchOptions) ([]BenchMetric, error) {
	filter := cmp.Or(strings.TrimSpace(opts.Filter), ".")
	args := []string{
		"test", "-run=^$", "-bench=" + filter, "-benchmem", fmt.Sprintf("-count=%d", opts.Count),
		"-timeout=" + invocationTimeout(ctx, opts.Timeout, defaultBenchTimeout).String(),
	}
	if opts.Short {
		args = append(args, "-short")
	}
	if bt := strings.TrimSpace(opts.BenchTime); bt != "" {
		args = append(args, "-benchtime="+bt)
	}
	args = append(args, pkgs...)
	res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "go", Args: args})
	if err != nil {
		return nil, fmt.Errorf("go bench failed: %s", tailProcOutput(res, err))
	}
	return parseGoBenchOutput(string(res.Stdout)), nil
}

func (goBenchDriver) RunVerify(ctx context.Context, root string, opts VerifyOptions) (VerifyReport, error) {
	started := time.Now()
	pkgs := opts.Targets
	if len(pkgs) == 0 {
		pkgs = []string{"./..."}
	}
	rep := VerifyReport{Lang: string(LangGo), Targets: pkgs}
	if res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "go", Args: []string{"build", "./..."}}); err != nil {
		rep.DurationMS = elapsedMS(started)
		rep.Summary = "go build failed: " + tailProcOutput(res, err)
		return rep, ctx.Err()
	}
	rep.BuildOK = true
	if res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "go", Args: append([]string{"vet"}, pkgs...)}); err != nil {
		rep.DurationMS = elapsedMS(started)
		rep.Summary = "go vet failed: " + tailProcOutput(res, err)
		return rep, ctx.Err()
	}
	rep.VetOK = true
	testArgs := []string{"test", "-count=1", "-timeout=" + invocationTimeout(ctx, opts.Timeout, defaultVerifyTimeout).String()}
	if opts.Race {
		testArgs = append(testArgs, "-race")
	}
	if opts.Short {
		testArgs = append(testArgs, "-short")
	}
	testArgs = append(testArgs, pkgs...)
	if res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "go", Args: testArgs}); err != nil {
		rep.DurationMS = elapsedMS(started)
		rep.Summary = "go test failed: " + tailProcOutput(res, err)
		return rep, ctx.Err()
	}
	rep.TestOK = true
	rep.Passed = true
	rep.DurationMS = elapsedMS(started)
	rep.Summary = "go build, vet, and tests passed"
	return rep, nil
}

func discoverGoBenchPkgs(root string) ([]string, error) {
	seen := map[string]bool{}
	for _, top := range []string{"internal", "cmd"} {
		base := filepath.Join(root, top)
		if _, err := os.Stat(base); err != nil {
			continue
		}
		err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			raw, rerr := os.ReadFile(p)
			if rerr == nil && strings.Contains(string(raw), "func Benchmark") {
				if rel, rerr := filepath.Rel(root, filepath.Dir(p)); rerr == nil {
					seen["./"+filepath.ToSlash(rel)] = true
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(seen))
	for pkg := range seen {
		out = append(out, pkg)
	}
	sort.Strings(out)
	return out, nil
}

func parseGoBenchOutput(stdout string) []BenchMetric {
	var raw []BenchMetric
	pkg := ""
	for line := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(trimmed, "pkg:"); ok {
			pkg = strings.TrimSpace(after)
			continue
		}
		if m, ok := parseGoBenchLine(pkg, trimmed); ok {
			raw = append(raw, m)
		}
	}
	return averageBenchMetrics(raw)
}

func parseGoBenchLine(pkg, line string) (BenchMetric, bool) {
	if !strings.HasPrefix(line, "Benchmark") || !strings.Contains(line, "ns/op") {
		return BenchMetric{}, false
	}
	fields := strings.Fields(line)
	if len(fields) < 4 {
		return BenchMetric{}, false
	}
	iters, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return BenchMetric{}, false
	}
	m := BenchMetric{Target: pkg, Name: stripProcsSuffix(fields[0]), Iterations: iters}
	for i := 2; i+1 < len(fields); i += 2 {
		val, perr := strconv.ParseFloat(fields[i], 64)
		if perr != nil {
			continue
		}
		switch fields[i+1] {
		case "ns/op":
			m.NsPerOp = val
		case "B/op":
			m.BytesPerOp = int64(val)
		case "allocs/op":
			m.AllocsPerOp = int64(val)
		case "tokens/op":
			m.TokensPerOp = val
		case "input-tokens/op":
			m.InputTokensOp = val
		case "output-tokens/op":
			m.OutputTokensOp = val
		case "cache-read-tokens/op":
			m.CacheReadTokensOp = val
		case "cache-write-tokens/op":
			m.CacheWriteTokensOp = val
		case "reasoning-tokens/op":
			m.ReasoningTokensOp = val
		case "ttft-ms/op":
			m.TTFTMsOp = val
		case "decode-ms/op":
			m.DecodeMsOp = val
		case "tool-wait-ms/op":
			m.ToolWaitMsOp = val
		case "parallelism/op":
			m.ParallelismOp = val
		}
	}
	return m, m.NsPerOp > 0
}

func stripProcsSuffix(name string) string {
	idx := strings.LastIndexByte(name, '-')
	if idx <= 0 || idx+1 >= len(name) {
		return name
	}
	if _, err := strconv.Atoi(name[idx+1:]); err != nil {
		return name
	}
	return name[:idx]
}

type benchSampleAcc struct {
	target        string
	name          string
	iters         int64
	ns            []float64
	bytesSamples  []float64
	tokens        []float64
	cacheReads    []float64
	bytes         int64
	allocs        int64
	tokSum        float64
	inTokSum      float64
	outTokSum     float64
	cacheReadSum  float64
	cacheWriteSum float64
	reasonSum     float64
	ttftSum       float64
	decodeSum     float64
	toolWaitSum   float64
	parSum        float64
	stageSums     map[string]float64
	hasTokenCount bool
}

func (a *benchSampleAcc) add(s BenchMetric) {
	a.iters += s.Iterations
	a.ns = append(a.ns, s.NsPerOp)
	a.bytes += s.BytesPerOp
	a.bytesSamples = append(a.bytesSamples, float64(s.BytesPerOp))
	a.allocs += s.AllocsPerOp
	a.ttftSum += s.TTFTMsOp
	a.decodeSum += s.DecodeMsOp
	a.toolWaitSum += s.ToolWaitMsOp
	a.parSum += s.ParallelismOp
	if len(s.StageDurationsMS) > 0 {
		if a.stageSums == nil {
			a.stageSums = make(map[string]float64, len(s.StageDurationsMS))
		}
		for k, v := range s.StageDurationsMS {
			a.stageSums[k] += v
		}
	}
	if s.TokensPerOp > 0 || s.InputTokensOp > 0 || s.OutputTokensOp > 0 || s.CacheReadTokensOp > 0 || s.ReasoningTokensOp > 0 {
		a.hasTokenCount = true
		a.tokens = append(a.tokens, s.TokensPerOp)
		a.cacheReads = append(a.cacheReads, s.CacheReadTokensOp)
		a.tokSum += s.TokensPerOp
		a.inTokSum += s.InputTokensOp
		a.outTokSum += s.OutputTokensOp
		a.cacheReadSum += s.CacheReadTokensOp
		a.cacheWriteSum += s.CacheWriteTokensOp
		a.reasonSum += s.ReasoningTokensOp
	}
}

func (a *benchSampleAcc) metric() BenchMetric {
	n := int64(len(a.ns))
	var sum float64
	for _, v := range a.ns {
		sum += v
	}
	fn := float64(n)
	m := BenchMetric{
		Target: a.target, Name: a.name, Iterations: a.iters / n, NsPerOp: round2(sum / fn),
		BytesPerOp: a.bytes / n, AllocsPerOp: a.allocs / n, SamplesNs: a.ns, MedianNsOp: round2(medianFloat(a.ns)),
		SamplesBytes: a.bytesSamples,
		TTFTMsOp:     round2(a.ttftSum / fn), DecodeMsOp: round2(a.decodeSum / fn),
		ToolWaitMsOp: round2(a.toolWaitSum / fn), ParallelismOp: round2(a.parSum / fn),
	}
	if len(a.stageSums) > 0 {
		m.StageDurationsMS = make(map[string]float64, len(a.stageSums))
		for k, v := range a.stageSums {
			m.StageDurationsMS[k] = round2(v / fn)
		}
	}
	if a.hasTokenCount && len(a.tokens) > 0 {
		tn := float64(len(a.tokens))
		m.TokensPerOp = round2(a.tokSum / tn)
		m.InputTokensOp = round2(a.inTokSum / tn)
		m.OutputTokensOp = round2(a.outTokSum / tn)
		m.CacheReadTokensOp = round2(a.cacheReadSum / tn)
		m.CacheWriteTokensOp = round2(a.cacheWriteSum / tn)
		m.ReasoningTokensOp = round2(a.reasonSum / tn)
		m.SamplesTokens = a.tokens
		m.SamplesCacheRead = a.cacheReads
	}
	return m
}

func averageBenchMetrics(samples []BenchMetric) []BenchMetric {
	grouped := map[string]*benchSampleAcc{}
	var order []string
	for _, s := range samples {
		k := benchKey(s.Target, s.Name)
		a, ok := grouped[k]
		if !ok {
			a = &benchSampleAcc{target: s.Target, name: s.Name}
			grouped[k] = a
			order = append(order, k)
		}
		a.add(s)
	}
	sort.Strings(order)
	out := make([]BenchMetric, 0, len(order))
	for _, k := range order {
		out = append(out, grouped[k].metric())
	}
	return out
}

func medianFloat(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	mid := len(s) / 2
	if len(s)%2 == 1 {
		return s[mid]
	}
	return (s[mid-1] + s[mid]) / 2
}

func elapsedMS(started time.Time) float64 {
	return float64(time.Since(started)) / float64(time.Millisecond)
}
