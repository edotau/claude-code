package cli

import (
	"context"
	"errors"
	"io"

	"github.com/edotau/claude-code/internal/core/graph"
)

var errUnwiredGraphBackend = errors.New("graph backend not wired yet")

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

// GraphBackend decouples the CLI shell from internal/tools/codegraph until wired.
type GraphBackend interface {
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

type unwiredGraphBackend struct{}

func (unwiredGraphBackend) Query(context.Context, graph.Query) (graph.Result, error) {
	return graph.Result{}, errUnwiredGraphBackend
}

func (unwiredGraphBackend) Sync(context.Context, SyncOpts) (SyncResult, error) {
	return SyncResult{}, errUnwiredGraphBackend
}

func (unwiredGraphBackend) Readme(context.Context, ReadmeOpts) (ReadmeResult, error) {
	return ReadmeResult{}, errUnwiredGraphBackend
}

func (unwiredGraphBackend) RenderView(graph.View, string) (string, error) {
	return "", errUnwiredGraphBackend
}

func (unwiredGraphBackend) RenderCheck(r graph.CheckReport, showWaived bool) string {
	return formatCheckReport(r, showWaived)
}

func (unwiredGraphBackend) RenderSplitMermaid(s graph.Split) string {
	return formatSplitMermaid(s)
}

func (unwiredGraphBackend) ServeMCP(context.Context, string, io.Reader, io.Writer) error {
	return errUnwiredGraphBackend
}
