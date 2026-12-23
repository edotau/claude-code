package codegraph

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/codegraph/extract"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

const defaultReadme = "README.md"

// Service opens the index of a query's checkout, answers, and closes it; the CLI and the MCP server share it.
type Service struct {
	StateDir string
}

var _ graph.Querier = (*Service)(nil)

func NewService(stateDir string) *Service { return &Service{StateDir: stateDir} }

// Query answers q; rules "-" reads the rule file from standard input.
func (s *Service) Query(ctx context.Context, q graph.Query) (graph.Result, error) {
	var rules []byte
	if q.Rules == "-" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return graph.Result{}, fmt.Errorf("read rules from standard input: %w", err)
		}
		rules = data
	}
	return s.QueryWithRules(ctx, q, rules)
}

// QueryWithRules answers q with rule-file bytes the caller already holds; nil means the checkout's layers.toml.
func (s *Service) QueryWithRules(ctx context.Context, q graph.Query, rules []byte) (result graph.Result, err error) {
	root, err := checkoutRoot(q.Root)
	if err != nil {
		return graph.Result{}, err
	}
	q.Root = root
	q = q.Normalized()
	if q.Op == graph.OpSlice && q.Sync == graph.SyncAuto && IsDirectSliceQuery(root, q) {
		q.Sync = graph.SyncSkip
	}
	open := Open
	if q.Sync == graph.SyncSkip {
		open = OpenReadOnly
	}
	idx, err := open(ctx, root, s.StateDir)
	if err != nil {
		return graph.Result{}, err
	}
	defer func() { err = errors.Join(err, idx.Close()) }()
	if rules != nil {
		idx.SetRulesData(rules)
	}
	return idx.Query(ctx, q)
}

// Sync runs one sync on the checkout at root.
func (s *Service) Sync(ctx context.Context, root string, opts SyncOptions) (report SyncReport, err error) {
	root, err = checkoutRoot(root)
	if err != nil {
		return report, err
	}
	idx, err := Open(ctx, root, s.StateDir)
	if err != nil {
		return report, err
	}
	defer func() { err = errors.Join(err, idx.Close()) }()
	return idx.Sync(ctx, opts)
}

// Resolve implements graph.Resolver against the checkout's existing index without syncing it.
func (s *Service) Resolve(ctx context.Context, root, ref string) (graph.Node, bool) {
	root, err := checkoutRoot(root)
	if err != nil {
		return graph.Node{}, false
	}
	idx, err := OpenReadOnly(ctx, root, s.StateDir)
	if err != nil {
		return graph.Node{}, false
	}
	defer func() { _ = idx.Close() }()
	return idx.Resolve(ctx, root, ref)
}

// ResolveEach implements graph.BatchResolver on one read-only index, without syncing it.
func (s *Service) ResolveEach(ctx context.Context, root string, refs []string) ([]bool, error) {
	root, err := checkoutRoot(root)
	if err != nil {
		return nil, err
	}
	idx, err := OpenReadOnly(ctx, root, s.StateDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = idx.Close() }()
	return idx.resolveEach(ctx, refs)
}

// Readme renders the README structure block; write replaces it in place, check reports what differs.
func (s *Service) Readme(ctx context.Context, root, readmeFile, rulesPath string, write, check bool) (
	layers.ReadmeDiff, string, bool, error) {
	root, err := checkoutRoot(root)
	if err != nil {
		return layers.ReadmeDiff{}, "", false, err
	}
	rules, ok, err := loadRules(root, rulesPath, nil)
	if err != nil {
		return layers.ReadmeDiff{}, "", false, err
	}
	if !ok {
		return layers.ReadmeDiff{}, "", false, fmt.Errorf("no rule file: add %s at %s", defaultRulesFile, root)
	}
	scanned, err := scanImports(ctx, root, rules, false, graph.OpView, extract.ImportCache{})
	if err != nil {
		return layers.ReadmeDiff{}, "", false, err
	}
	built := make([]string, 0, len(scanned.scan.Packages))
	for _, pkg := range scanned.scan.Packages {
		built = append(built, pkg.Path)
	}
	violations := layers.Check(rules, scanned.checkInput(graph.Query{})).Violations
	view := layers.BuildView(rules, graph.ViewLayer, scanned.scan.Packages, scanned.scan.Files,
		scanned.scan.PkgEdges, violations)
	rendered := layers.RenderStructure(rules, built, view)
	if readmeFile == "" {
		readmeFile = defaultReadme
	}
	if !filepath.IsAbs(readmeFile) {
		readmeFile = filepath.Join(root, readmeFile)
	}
	switch {
	case check:
		diff, err := layers.CheckReadme(readmeFile, rules, built, view)
		if err == nil && !scanned.scan.Complete {
			diff.Equal = false
			diff.Changed = append(slices.Clone(diff.Changed), scanned.incomplete())
		}
		return diff, rendered, false, err
	case !scanned.scan.Complete:
		return layers.ReadmeDiff{}, "", false, fmt.Errorf("structure not rendered: %s", scanned.incomplete())
	case write:
		changed, err := layers.WriteReadme(readmeFile, rendered)
		return layers.ReadmeDiff{Equal: !changed}, rendered, changed, err
	}
	return layers.ReadmeDiff{}, rendered, false, nil
}

// checkoutRoot defaults an empty root to the checkout of the working directory, else the directory itself.
func checkoutRoot(root string) (string, error) {
	if root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		root = cwd
		if repo, err := paths.RepoRoot(cwd); err == nil {
			root = repo
		}
	}
	return fsx.Canonical(root)
}
