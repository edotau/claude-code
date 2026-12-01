package waves

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/router"
)

// LaunchFunc is Launch's signature; a caller's test seam passes its own.
type LaunchFunc func(ctx context.Context, executable string, specs []Spec, options LaunchOptions) ([]Envelope, error)

// PartitionRun is what `plan partition` asked for: the checkout, the task to dispatch and how to print.
type PartitionRun struct {
	Top, Task, Agent, TargetFile string
	ReadOnly, Contract, JSON     bool
	Route                        func() ([]string, error) // ask.RouteFlags.Args, read only when leaves dispatch
	Launch                       LaunchFunc               // nil is Launch
}

// FinishPartition prints res, or with a task on a swarm dispatches one leaf per partition; it returns the exit code.
func FinishPartition(res plans.PartitionResult, o PartitionRun) int {
	res = res.WithWaves(partitionWaveSize())
	if strings.TrimSpace(o.Task) != "" && res.Mode == "swarm" {
		return runPartition(res, o)
	}
	if o.Contract {
		var err error
		if res, err = contractPartition(res, o.TargetFile); err != nil {
			return helptext.FailUsage("plan partition: %v", err)
		}
	}
	if o.JSON {
		return helptext.WriteJSONOrFail("plan partition", res)
	}
	return PrintPartition(res)
}

func contractPartition(res plans.PartitionResult, targetFile string) (plans.PartitionResult, error) {
	out := res
	out.Partitions = slices.Clone(res.Partitions)
	for i := range out.Partitions {
		owns, err := partitionContractOwns(res.Partitions, i, targetFile)
		if err != nil {
			return plans.PartitionResult{}, err
		}
		out.Partitions[i].Owns = owns
	}
	return out, nil
}

// PrintPartition prints the mode line and the task lines a plan can take as they are.
func PrintPartition(res plans.PartitionResult) int {
	text, err := res.Render()
	if err != nil {
		return helptext.FailUsage("plan partition: %v", err)
	}
	c := res.Counts
	fmt.Printf("mode: %s (%d files, %d dirs, %d packages)\n", res.Mode, c.Files, c.Directories, c.Packages)
	if res.Large {
		fmt.Printf("%s\n\n", partitionLargeLine(res))
	}
	fmt.Print(text)
	return 0
}

func partitionLargeLine(res plans.PartitionResult) string {
	return fmt.Sprintf("large: %d packages; queued as %d chunks in %d waves", res.Counts.Packages, res.Chunks, res.Waves)
}

// partitionWaveSize is the in-flight dispatch cap, the same one `plan ready` counts slots against.
func partitionWaveSize() int { return max(router.CurrentLimits().Total, 1) }

// PartitionLeaf is one dispatched partition's outcome.
type PartitionLeaf struct {
	ID        string                 `json:"id"`
	Root      string                 `json:"root"`
	Owns      []string               `json:"owns"`
	Status    string                 `json:"status"`
	Dispatch  string                 `json:"dispatch_id,omitempty"`
	Report    string                 `json:"report"`
	Result    string                 `json:"result"`
	Blocked   string                 `json:"blocked,omitempty"`
	Contracts []wire.SubtreeContract `json:"subtree_index,omitempty"`
	Findings  []ContractFinding      `json:"findings,omitempty"`
}

// runPartition dispatches one leaf per swarm partition and prints each outcome; exit 1 when any leaf is not ok.
func runPartition(res plans.PartitionResult, o PartitionRun) int {
	routeArgs, err := o.Route()
	if err != nil {
		return helptext.FailUsage("plan partition: %v", err)
	}
	specs, lOpts, err := buildPartitionLaunch(res, o, routeArgs)
	if err != nil {
		return helptext.FailUsage("plan partition: %v", err)
	}
	if res.Large {
		fmt.Fprintln(os.Stderr, partitionLargeLine(res))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	launch := o.Launch
	if launch == nil {
		launch = Launch
	}
	envs, runErr := PartitionWaves(ctx, specs, lOpts, partitionWaveSize(), launch)
	leaves, code := CollectPartitionLeaves(res, specs, lOpts.Slug, envs, o.ReadOnly || o.Contract)
	if runErr != nil {
		fmt.Fprintf(os.Stderr, "plan partition: %v\n", runErr)
		code = 1
	}
	merged, code := finishContractRun(o, mergeLeafContracts(leaves), leaves, code)
	if o.JSON {
		return max(code, helptext.WriteJSONOrFail("plan partition", leaves))
	}
	PrintLeafLines(leaves)
	for _, c := range merged.SubtreeIndex {
		fmt.Printf("%s — %s\n", c.Path, c.Summary)
	}
	return code
}

func finishContractRun(o PartitionRun, merged wire.SubtreeIndex, leaves []PartitionLeaf, code int) (wire.SubtreeIndex, int) {
	if !o.Contract {
		return merged, code
	}
	full, findings, err := finalizeContracts(o.Top, merged, o.TargetFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "plan partition: rollup: %v\n", err)
		code = 1
	}
	if len(findings) > 0 {
		attachFindings(leaves, findings)
		printContractFindings(findings)
		code = 1
	}
	return full, code
}

func mergeLeafContracts(leaves []PartitionLeaf) wire.SubtreeIndex {
	var idx []wire.SubtreeIndex
	for _, l := range leaves {
		idx = append(idx, wire.SubtreeIndex{SubtreeIndex: l.Contracts})
	}
	return (wire.SubtreeIndex{}).Merge(idx...)
}

// finalizeContracts rolls up missing intermediate/root blueprints bottom-up and runs deterministic verification.
func finalizeContracts(root string, idx wire.SubtreeIndex, targetFile string) (wire.SubtreeIndex, []ContractFinding, error) {
	if len(idx.SubtreeIndex) == 0 {
		return idx, nil, nil
	}
	full := withAncestorBlueprints(idx)
	entries := toSubtreeEntries(full)
	base := commonContractRoot(entries)
	var errs []error
	for i := range slices.Backward(entries) {
		kind, kids := assets.ClassifyContract(entries[i], entries, base)
		if kind == assets.ContractPeanut {
			continue
		}
		mdRel := contractMDPath(entries[i].Path, targetFile)
		abs := filepath.Join(root, filepath.FromSlash(mdRel))
		existing, _ := os.ReadFile(abs)
		body := assets.RenderSubtreeContractAt(root, entries[i], kids, kind, targetFile, existing)
		if err := paths.AtomicWrite(abs, []byte(body), 0o644); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", mdRel, err))
		}
	}
	return full, VerifyContracts(root, full, targetFile), errors.Join(errs...)
}

// withAncestorBlueprints adds missing intermediate directories up to the common ancestor so blueprints roll up cleanly.
func withAncestorBlueprints(idx wire.SubtreeIndex) wire.SubtreeIndex {
	have := map[string]bool{}
	dirs := make([]string, 0, len(idx.SubtreeIndex))
	for _, c := range idx.SubtreeIndex {
		p := path.Clean(filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(c.Path), "./")))
		have[p] = true
		dirs = append(dirs, p)
	}
	base := commonPathDir(dirs)
	var extra []wire.SubtreeContract
	for _, d := range dirs {
		extra = appendMissingAncestors(extra, d, base, have)
	}
	merged := idx.Merge(wire.SubtreeIndex{SubtreeIndex: extra})
	slices.SortStableFunc(merged.SubtreeIndex, func(a, b wire.SubtreeContract) int {
		return strings.Count(a.Path, "/") - strings.Count(b.Path, "/")
	})
	return merged
}

func appendMissingAncestors(dst []wire.SubtreeContract, dir, base string, have map[string]bool) []wire.SubtreeContract {
	for cur := path.Dir(dir); cur != "" && cur != "/" && !have[cur]; cur = path.Dir(cur) {
		if base != "." && cur != base && !strings.HasPrefix(cur, base+"/") {
			break
		}
		have[cur] = true
		dst = append(dst, wire.SubtreeContract{Path: cur, Summary: fmt.Sprintf("Subtree blueprint for `%s`.", cur)})
		if cur == base || cur == "." {
			break
		}
	}
	return dst
}

func commonContractRoot(entries []assets.SubtreeEntry) string {
	dirs := make([]string, len(entries))
	for i, e := range entries {
		dirs[i] = e.Path
	}
	return commonPathDir(dirs)
}

func commonPathDir(dirs []string) string {
	if len(dirs) == 0 {
		return "."
	}
	root := path.Clean(dirs[0])
	for _, d := range dirs[1:] {
		c := path.Clean(d)
		for root != "." && c != root && !strings.HasPrefix(c, root+"/") {
			root = path.Dir(root)
		}
	}
	return root
}

func attachFindings(leaves []PartitionLeaf, findings []ContractFinding) {
	for _, f := range findings {
		for i := range leaves {
			r := path.Clean(filepath.ToSlash(leaves[i].Root))
			p := path.Clean(filepath.ToSlash(f.Path))
			if p == r || strings.HasPrefix(p, r+"/") || r == "." {
				leaves[i].Findings = append(leaves[i].Findings, f)
				break
			}
		}
	}
}

func printContractFindings(findings []ContractFinding) {
	for _, f := range findings {
		if f.Target != "" {
			fmt.Fprintf(os.Stderr, "contract verify: %s: %s: %s (%s)\n", f.Path, f.Rule, f.Msg, f.Target)
		} else {
			fmt.Fprintf(os.Stderr, "contract verify: %s: %s: %s\n", f.Path, f.Rule, f.Msg)
		}
	}
}

// PartitionWaves launches specs bottom-up (deepest first) size at a time, propagating merged SubtreeIndex upward.
func PartitionWaves(ctx context.Context, specs []Spec, lOpts LaunchOptions, size int, launch LaunchFunc) ([]Envelope, error) {
	var envs []Envelope
	var runErr error
	tiers := PostOrderSpecs(specs)
	idx := lOpts.SubtreeIndex
	waveNum := 0
	for _, tier := range tiers {
		for i := 0; i < len(tier); i += size {
			batch := tier[i:min(i+size, len(tier))]
			if err := ctx.Err(); err != nil { // an interrupt leaves the later waves unrun
				return envs, errors.Join(runErr, err)
			}
			waveNum++
			fmt.Fprintf(os.Stderr, "wave %d: %d chunks\n", waveNum, len(batch))
			o := lOpts
			o.Wave, o.SubtreeIndex = batch, idx
			out, err := launch(ctx, "", batch, o)
			envs, runErr = append(envs, out...), errors.Join(runErr, err)
			idx = idx.Merge(waveSubtreeIndex(batch, lOpts.Slug, out))
		}
	}
	return envs, runErr
}

func waveSubtreeIndex(batch []Spec, slug string, envs []Envelope) wire.SubtreeIndex {
	byID := make(map[string]Envelope, len(envs))
	for _, e := range envs {
		byID[e.TaskID] = e
	}
	var out wire.SubtreeIndex
	for _, sp := range batch {
		root := "."
		if len(sp.Owns) > 0 {
			root = sp.Owns[0]
		}
		e, ok := byID[LeafID(slug, sp.ID)]
		if !ok {
			e = Envelope{Status: "not run"}
		}
		cs := decodeLeafContracts(root, e, sp.Mode == "read-only review")
		out = out.Merge(wire.SubtreeIndex{SubtreeIndex: cs})
	}
	return out
}

func decodeLeafContracts(root string, e Envelope, scout bool) []wire.SubtreeContract {
	if e.Handback != nil && len(e.Handback.SubtreeIndex.SubtreeIndex) > 0 {
		return e.Handback.SubtreeIndex.SubtreeIndex
	}
	if e.Result != "" {
		if raw, err := os.ReadFile(e.Result); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			if cs, _, decErr := wire.DecodeSubtreeIndex(string(raw)); decErr == nil && len(cs) > 0 {
				return cs
			}
		}
	}
	if e.Status != "ok" {
		return []wire.SubtreeContract{wire.PlaceholderContract(root, scout)}
	}
	return nil
}

// PrintLeafLines prints one line per leaf, with the reason when it is not ok; an empty dispatch id leaves no gap.
func PrintLeafLines(leaves []PartitionLeaf) {
	for _, l := range leaves {
		line := fmt.Sprintf("%s %s: %s", l.ID, l.Root, l.Status)
		if l.Dispatch != "" {
			line += " " + l.Dispatch
		}
		line += " report"
		if l.Report != "" {
			line += " " + l.Report
		}
		if l.Status != "ok" && l.Blocked != "" {
			line += " blocked: " + l.Blocked
		}
		fmt.Println(line)
	}
}

func buildPartitionLaunch(res plans.PartitionResult, o PartitionRun, routeArgs []string) ([]Spec, LaunchOptions, error) {
	var specs []Spec
	var err error
	if o.Contract {
		specs, err = ContractSpecs(res, o.Task, o.Agent, o.Top, o.TargetFile)
	} else {
		specs, err = PartitionSpecs(res, o.Task, o.Agent, o.Top)
	}
	if err != nil {
		return nil, LaunchOptions{}, err
	}
	lOpts := LaunchOptions{Slug: "partition-" + time.Now().Format("20060102T150405"),
		ReportsDir: paths.MemorySubDir("reports"), Route: routeArgs, Wave: specs,
		Fingerprint: func(own string) (string, error) {
			return FingerprintTree(o.Top, filepath.Join(o.Top, own)) // owns are repo-relative, the cwd may not be
		}}
	if o.ReadOnly {
		lOpts.OutputSchema = wire.HandbackSchema(false)
		for i := range specs {
			specs[i].Mode, specs[i].Verify = "read-only review", "true"
		}
	}
	return specs, lOpts, nil
}

// CollectPartitionLeaves pairs each spec with its envelope by slugged task id; a spec with none is a failed leaf.
func CollectPartitionLeaves(res plans.PartitionResult, specs []Spec, slug string, envs []Envelope, readOnly bool) ([]PartitionLeaf, int) {
	leaves, code := make([]PartitionLeaf, 0, len(specs)), 0
	byID := make(map[string]Envelope, len(envs))
	for _, e := range envs {
		byID[e.TaskID] = e
	}
	for i, sp := range specs {
		e, ok := byID[LeafID(slug, sp.ID)]
		if !ok {
			e = Envelope{Status: "not run", Blocked: "no result returned"}
		}
		leaf := PartitionLeaf{ID: sp.ID, Root: res.Partitions[i].Root, Owns: sp.Owns,
			Status: e.Status, Dispatch: e.DispatchID, Report: e.Report, Result: e.Result, Blocked: e.Blocked}
		if readOnly {
			leaf.Contracts = decodeLeafContracts(res.Partitions[i].Root, e, true)
		} else if e.Status != "ok" {
			leaf.Contracts = []wire.SubtreeContract{wire.PlaceholderContract(res.Partitions[i].Root, false)}
		}
		leaves = append(leaves, leaf)
		if e.Status != "ok" {
			code = 1
		}
	}
	return leaves, code
}
