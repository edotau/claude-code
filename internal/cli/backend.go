package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/codegraph"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
	"github.com/edotau/claude-code/internal/tools/codegraph/serve"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
)

// SyncOpts configures an incremental or full codegraph sync.
type SyncOpts struct {
	Root       string
	Full       bool
	SyntaxOnly bool
	NoHistory  bool
}

// SyncResult reports the snapshot and counters after a sync run.
type SyncResult struct {
	Snapshot        graph.Snapshot `json:"snapshot"`
	ParsedFiles     int            `json:"parsed_files"`
	DeletedFiles    int            `json:"deleted_files"`
	RetypedPackages int            `json:"retyped_packages"`
	PrunedDBs       int            `json:"pruned_dbs"`
	Notes           []string       `json:"notes,omitempty"`
}

// ReadmeOpts configures README structure rendering, writing, or drift checking.
type ReadmeOpts struct {
	Root  string
	File  string
	Rules string
	Write bool
	Check bool
}

// ReadmeResult reports README structure comparison or update results.
type ReadmeResult struct {
	Changed      bool     `json:"changed"`
	Equal        bool     `json:"equal"`
	Added        []string `json:"added,omitempty"`
	Removed      []string `json:"removed,omitempty"`
	ChangedItems []string `json:"changed_items,omitempty"`
	Rendered     string   `json:"rendered,omitempty"`
}

// GraphBackend keeps graph and memory I/O behind the CLI's concrete wiring.
type GraphBackend interface {
	memo.NoteLookup
	Query(ctx context.Context, q graph.Query) (graph.Result, error)
	Sync(ctx context.Context, opts SyncOpts) (SyncResult, error)
	Readme(ctx context.Context, opts ReadmeOpts) (ReadmeResult, error)
	RenderView(v graph.View, format string) (string, error)
	RenderCheck(r graph.CheckReport, showWaived bool) string
	RenderSplitMermaid(s graph.Split) string
	ServeMCP(ctx context.Context, root string, in io.Reader, out io.Writer) error
}

func defaultGraphBackend() GraphBackend {
	return newWiredGraphBackend()
}

type wiredGraphBackend struct {
	svc *codegraph.Service
}

func newWiredGraphBackend() GraphBackend {
	return &wiredGraphBackend{svc: codegraph.NewService(paths.StateDir())}
}

func (b *wiredGraphBackend) Query(ctx context.Context, q graph.Query) (graph.Result, error) {
	return b.svc.Query(ctx, q)
}

func (b *wiredGraphBackend) NotesFor(ctx context.Context, nodes []graph.NodeID) ([]memo.IndexRow, error) {
	dir, dbPath := bank.DefaultPaths()
	store, err := bank.OpenReadOnly(dir, dbPath)
	if err != nil {
		return nil, err
	}
	rows, err := store.NotesFor(ctx, nodes)
	return rows, errors.Join(err, store.Close())
}

func (b *wiredGraphBackend) Sync(ctx context.Context, opts SyncOpts) (SyncResult, error) {
	rep, err := b.svc.Sync(ctx, opts.Root, codegraph.SyncOptions{
		Full:       opts.Full,
		SyntaxOnly: opts.SyntaxOnly,
		NoHistory:  opts.NoHistory,
	})
	if err != nil {
		return SyncResult{}, err
	}
	return SyncResult{
		Snapshot:        rep.Snapshot,
		ParsedFiles:     rep.ParsedFiles,
		DeletedFiles:    rep.DeletedFiles,
		RetypedPackages: rep.RetypedPackages,
		PrunedDBs:       rep.PrunedDBs,
		Notes:           rep.Notes,
	}, nil
}

func (b *wiredGraphBackend) Readme(ctx context.Context, opts ReadmeOpts) (ReadmeResult, error) {
	diff, rendered, changed, err := b.svc.Readme(ctx, opts.Root, opts.File, opts.Rules, opts.Write, opts.Check)
	if err != nil {
		return ReadmeResult{}, err
	}
	return ReadmeResult{
		Changed:      changed,
		Equal:        diff.Equal,
		Added:        diff.Added,
		Removed:      diff.Removed,
		ChangedItems: diff.Changed,
		Rendered:     rendered,
	}, nil
}

func (b *wiredGraphBackend) RenderView(v graph.View, format string) (string, error) {
	switch format {
	case "", "text":
		return layers.RenderText(v), nil
	case "mermaid":
		return layers.RenderMermaid(v), nil
	case "dot":
		return layers.RenderDOT(v), nil
	default:
		return "", fmt.Errorf("unsupported view format %q", format)
	}
}

func (b *wiredGraphBackend) RenderCheck(r graph.CheckReport, showWaived bool) string {
	return layers.RenderCheckText(r, showWaived)
}

func (b *wiredGraphBackend) RenderSplitMermaid(s graph.Split) string {
	return formatSplitMermaid(s)
}

func (b *wiredGraphBackend) ServeMCP(ctx context.Context, root string, in io.Reader, out io.Writer) error {
	if root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		root = cwd
		if repo, err := paths.RepoRoot(cwd); err == nil {
			root = repo
		}
	}
	return serve.RunStdio(ctx, root, b.svc, in, out, toolmcp.ExplainArguments)
}
