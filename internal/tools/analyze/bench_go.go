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

func (goBenchDriver) RunBench(ctx context.Context, root string, opts BenchOptions) ([]string, []BenchMetric, error) {
	pkgs := opts.Targets
	if len(pkgs) == 0 {
		var err error
		pkgs, err = discoverGoBenchPkgs(root)
		if err != nil {
			return nil, nil, err
		}
		if len(pkgs) == 0 {
			return nil, nil, fmt.Errorf("analyze.bench: no Benchmark* functions found under %s", root)
		}
	}
	filter := cmp.Or(strings.TrimSpace(opts.Filter), ".")
	args := []string{"test", "-run=^$", "-bench=" + filter, "-benchmem", fmt.Sprintf("-count=%d", opts.Count)}
	if opts.Short {
		args = append(args, "-short")
	}
	if bt := strings.TrimSpace(opts.BenchTime); bt != "" {
		args = append(args, "-benchtime="+bt)
	}
	args = append(args, pkgs...)
	res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "go", Args: args})
	if err != nil {
		return nil, nil, fmt.Errorf("go bench failed: %s", tailProcOutput(res, err))
	}
	return pkgs, parseGoBenchOutput(string(res.Stdout)), nil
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
	testArgs := []string{"test", "-count=1"}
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

func averageBenchMetrics(samples []BenchMetric) []BenchMetric {
	type acc struct {
		target string
		name   string
		n      int64
		iters  int64
		ns     float64
		bytes  int64
		allocs int64
	}
	grouped := map[string]*acc{}
	var order []string
	for _, s := range samples {
		k := benchKey(s.Target, s.Name)
		a, ok := grouped[k]
		if !ok {
			a = &acc{target: s.Target, name: s.Name}
			grouped[k] = a
			order = append(order, k)
		}
		a.n++
		a.iters += s.Iterations
		a.ns += s.NsPerOp
		a.bytes += s.BytesPerOp
		a.allocs += s.AllocsPerOp
	}
	sort.Strings(order)
	out := make([]BenchMetric, 0, len(order))
	for _, k := range order {
		a := grouped[k]
		out = append(out, BenchMetric{
			Target:      a.target,
			Name:        a.name,
			Iterations:  a.iters / a.n,
			NsPerOp:     round2(a.ns / float64(a.n)),
			BytesPerOp:  a.bytes / a.n,
			AllocsPerOp: a.allocs / a.n,
		})
	}
	return out
}

func elapsedMS(started time.Time) float64 {
	return float64(time.Since(started)) / float64(time.Millisecond)
}
