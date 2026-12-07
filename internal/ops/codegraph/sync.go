// Package codegraph bridges per-repo codegraph indexes with the shared memory bank: it renders each repository's
// structure map as a repo-scoped memory note and answers read-only graph lookups for memory recall.
package codegraph

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	cg "github.com/edotau/claude-code/internal/tools/codegraph"
)

const (
	// NoteSubdir is the memory/ subdirectory where generated per-repo codegraph map notes live.
	NoteSubdir   = "codegraph"
	maxGroups    = 40
	maxEdges     = 30
	maxKeywords  = 24
	defaultLimit = 5
)

// Options configures a codegraph sync; zero fields default to the harness state and memory paths.
type Options struct {
	StateDir    string
	MemoryDir   string
	DBPath      string
	SkipReindex bool // skip bank Reindex/WriteIndex when the caller runs it next (e.g. install)
}

func (o Options) withDefaults() Options {
	memDir, dbPath := bank.DefaultPaths()
	if o.StateDir == "" {
		o.StateDir = paths.StateDir()
	}
	if o.MemoryDir == "" {
		o.MemoryDir = memDir
	}
	if o.DBPath == "" {
		o.DBPath = dbPath
	}
	return o
}

// SyncResult describes one repo's codegraph-to-memory sync.
type SyncResult struct {
	Repo       string `json:"repo"`
	Root       string `json:"root"`
	NotePath   string `json:"note_path"`
	Changed    bool   `json:"changed"`
	Indexed    bool   `json:"indexed"`
	UsedLayers bool   `json:"used_layers"`
	Files      int    `json:"files"`
	Packages   int    `json:"packages"`
	Symbols    int    `json:"symbols"`
}

// Sync updates root's codegraph DB, writes memory/codegraph/<repo>.md when changed, and reindexes memory.db.
func Sync(ctx context.Context, opts Options, root string) (SyncResult, error) {
	opts = opts.withDefaults()
	resolved, err := resolveRoot(root)
	if err != nil {
		return SyncResult{}, err
	}
	if isUnderDir(resolved, opts.MemoryDir) {
		return SyncResult{Root: resolved}, nil
	}
	repo := sanitizeRepo(paths.RepoName(resolved))
	svc := cg.NewService(opts.StateDir)
	syncRep, err := svc.Sync(ctx, resolved, cg.SyncOptions{})
	if err != nil {
		return SyncResult{}, fmt.Errorf("codegraph sync %s: %w", repo, err)
	}
	snap := syncRep.Snapshot
	body, keywords, usedLayers, err := renderMap(ctx, svc, resolved, repo, snap)
	if err != nil {
		return SyncResult{}, err
	}
	noteContent := formatNote(repo, snap, keywords, body)
	relPath := filepath.ToSlash(filepath.Join(NoteSubdir, repo+".md"))
	absPath := filepath.Join(opts.MemoryDir, filepath.FromSlash(relPath))
	changed, err := writeIfChanged(absPath, []byte(noteContent))
	if err != nil {
		return SyncResult{}, fmt.Errorf("codegraph write %s: %w", relPath, err)
	}
	var indexed bool
	if !opts.SkipReindex {
		indexed, err = syncBank(ctx, opts, relPath, changed)
		if err != nil {
			return SyncResult{}, err
		}
	}
	return SyncResult{
		Repo: repo, Root: resolved, NotePath: relPath, Changed: changed, Indexed: indexed,
		UsedLayers: usedLayers, Files: snap.Files, Packages: snap.Packages, Symbols: snap.Symbols,
	}, nil
}

func resolveRoot(root string) (string, error) {
	if strings.TrimSpace(root) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		root = wd
	}
	return paths.RepoRootOrDir(root), nil
}

// isUnderDir reports whether target equals dir or sits inside it, so the markdown memory bank is never indexed as code.
func isUnderDir(target, dir string) bool {
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(target))
	return err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
}

func sanitizeRepo(name string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(name) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return cmp.Or(strings.Trim(b.String(), "-"), "repo")
}

// renderMap prefers the layers.toml structure block when present, else falls back to a package/directory map.
func renderMap(ctx context.Context, svc *cg.Service, root, repo string, snap graph.Snapshot) (string, []string, bool, error) {
	if _, rendered, _, err := svc.Readme(ctx, root, "", "", false, false); err == nil && strings.TrimSpace(rendered) != "" {
		kw := layerKeywords(ctx, svc, root, repo)
		return strings.TrimSpace(rendered), kw, true, nil
	}
	viewRes, err := svc.Query(ctx, graph.Query{
		Root: root, Op: graph.OpView, Level: string(graph.ViewDir), Sync: graph.SyncSkip,
	})
	if err != nil {
		return "", nil, false, fmt.Errorf("codegraph view %s: %w", repo, err)
	}
	body, kw := renderGenericView(repo, snap, viewRes.View)
	return body, kw, false, nil
}

func layerKeywords(ctx context.Context, svc *cg.Service, root, repo string) []string {
	kw := []string{"codegraph", "architecture", "layers", "packages", "structure", "dependencies", repo}
	res, err := svc.Query(ctx, graph.Query{Root: root, Op: graph.OpView, Level: string(graph.ViewLayer), Sync: graph.SyncSkip})
	if err == nil && res.View != nil {
		for _, g := range res.View.Groups {
			kw = appendKeyword(kw, g.Name)
		}
	}
	return kw
}

func renderGenericView(repo string, snap graph.Snapshot, view *graph.View) (string, []string) {
	var b strings.Builder
	kw := []string{"codegraph", "architecture", "packages", "structure", "dependencies", repo}
	fmt.Fprintf(&b, "Root: `%s`\n", snap.Root)
	if snap.Module != "" {
		fmt.Fprintf(&b, "Module: `%s`\n", snap.Module)
	}
	fmt.Fprintf(&b, "Counts: %d packages, %d files, %d symbols, %d edges\n",
		snap.Packages, snap.Files, snap.Symbols, snap.Edges)
	if view == nil || len(view.Groups) == 0 {
		return b.String(), kw
	}
	groups := slices.Clone(view.Groups)
	slices.SortFunc(groups, func(a, b graph.Group) int {
		return cmp.Or(cmp.Compare(b.Files, a.Files), cmp.Compare(a.Name, b.Name))
	})
	b.WriteString("\n## Directories & Packages\n\n")
	for _, g := range groups[:min(len(groups), maxGroups)] {
		fmt.Fprintf(&b, "- `%s` — %d files, %d lines\n", g.Name, g.Files, g.Lines)
		kw = appendKeyword(kw, filepath.Base(g.Name))
	}
	if len(view.Edges) > 0 {
		edges := slices.Clone(view.Edges)
		slices.SortFunc(edges, func(a, b graph.GroupEdge) int {
			return cmp.Or(cmp.Compare(b.Sites, a.Sites), cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To))
		})
		b.WriteString("\n## Top Dependencies\n\n")
		for _, e := range edges[:min(len(edges), maxEdges)] {
			fmt.Fprintf(&b, "- `%s` -> `%s` (%d imports)\n", e.From, e.To, max(e.Sites, e.Packages))
		}
	}
	return b.String(), kw
}

func appendKeyword(dst []string, word string) []string {
	w := strings.ToLower(strings.TrimSpace(word))
	if w == "" || w == "." || len(dst) >= maxKeywords || slices.Contains(dst, w) {
		return dst
	}
	return append(dst, w)
}

func formatNote(repo string, snap graph.Snapshot, keywords []string, body string) string {
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "name: %q\n", "codegraph-"+repo)
	fmt.Fprintf(&b, "description: %q\n",
		fmt.Sprintf("Codebase architecture, packages, layers, and dependency map for %s (%d packages, %d files)",
			repo, snap.Packages, snap.Files))
	b.WriteString("metadata:\n")
	b.WriteString("  schema: 1\n")
	b.WriteString("  type: reference\n")
	fmt.Fprintf(&b, "  repo: %q\n", repo)
	b.WriteString("  tags: [codegraph, architecture, layers, structure]\n")
	quoted := make([]string, len(keywords))
	for i, k := range keywords {
		quoted[i] = fmt.Sprintf("%q", k)
	}
	fmt.Fprintf(&b, "  keywords: [%s]\n", strings.Join(quoted, ", "))
	b.WriteString("---\n\n")
	fmt.Fprintf(&b, "# Codegraph Map: %s\n\n", repo)
	b.WriteString(body)
	if !strings.HasSuffix(body, "\n") {
		b.WriteByte('\n')
	}
	return b.String()
}

func writeIfChanged(path string, content []byte) (bool, error) {
	if existing, err := os.ReadFile(path); err == nil && fsx.SHA256Bytes(existing) == fsx.SHA256Bytes(content) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if err := fsx.WriteAtomic(path, content, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func syncBank(ctx context.Context, opts Options, relPath string, changed bool) (bool, error) {
	if err := os.MkdirAll(opts.MemoryDir, 0o755); err != nil {
		return false, err
	}
	store, err := bank.Open(ctx, opts.MemoryDir, opts.DBPath)
	if err != nil {
		return false, fmt.Errorf("codegraph open bank: %w", err)
	}
	defer func() { _ = store.Close() }()
	known, err := store.KnownNote(ctx, relPath)
	if err != nil {
		return false, err
	}
	if !changed && known {
		return false, nil
	}
	stats, err := store.Reindex(ctx)
	if err != nil || stats.Busy {
		return false, err
	}
	_, err = store.WriteIndex(ctx, bank.DefaultIndexRows)
	return true, err
}
