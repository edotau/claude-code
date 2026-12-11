package codegraph

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/paths"
)

const (
	// RepoMapSubdir is the memory/ subdirectory where generated per-repo codegraph map notes live.
	RepoMapSubdir = "codegraph"
	maxMapGroups  = 40
	maxMapEdges   = 30
	maxMapKW      = 24
)

// RepoMap is one rendered repository codegraph memory note ready to persist in the memory bank.
type RepoMap struct {
	Repo       string `json:"repo"`
	Root       string `json:"root"`
	NotePath   string `json:"note_path"`
	Content    []byte `json:"-"`
	UsedLayers bool   `json:"used_layers"`
	Files      int    `json:"files"`
	Packages   int    `json:"packages"`
	Symbols    int    `json:"symbols"`
}

// RenderRepoMap syncs root's codegraph DB and renders its Markdown memory note; it skips roots inside memoryDir.
func RenderRepoMap(ctx context.Context, stateDir, memoryDir, root string) (RepoMap, error) {
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	resolved, err := resolveRepoRoot(root)
	if err != nil {
		return RepoMap{}, err
	}
	if isUnderDir(resolved, memoryDir) {
		return RepoMap{Root: resolved}, nil
	}
	repo := sanitizeRepoName(paths.RepoName(resolved))
	svc := NewService(stateDir)
	syncRep, err := svc.Sync(ctx, resolved, SyncOptions{})
	if err != nil {
		return RepoMap{}, fmt.Errorf("codegraph sync %s: %w", repo, err)
	}
	snap := syncRep.Snapshot
	body, keywords, usedLayers, err := renderRepoMapBody(ctx, svc, resolved, repo, snap)
	if err != nil {
		return RepoMap{}, err
	}
	relPath := filepath.ToSlash(filepath.Join(RepoMapSubdir, repo+".md"))
	return RepoMap{
		Repo: repo, Root: resolved, NotePath: relPath,
		Content:    []byte(formatRepoMapNote(repo, snap, keywords, body)),
		UsedLayers: usedLayers, Files: snap.Files, Packages: snap.Packages, Symbols: snap.Symbols,
	}, nil
}

// isUnderDir reports whether target equals dir or sits inside it so the markdown bank is never indexed as code.
func isUnderDir(target, dir string) bool {
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(target))
	return err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
}

func sanitizeRepoName(name string) string {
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

// renderRepoMapBody prefers the layers.toml structure block when present, else falls back to a package/directory map.
func renderRepoMapBody(ctx context.Context, svc *Service, root, repo string, snap graph.Snapshot) (string, []string, bool, error) {
	if _, rendered, _, err := svc.Readme(ctx, root, "", "", false, false); err == nil && strings.TrimSpace(rendered) != "" {
		return strings.TrimSpace(rendered), layerMapKeywords(ctx, svc, root, repo), true, nil
	}
	viewRes, err := svc.Query(ctx, graph.Query{
		Root: root, Op: graph.OpView, Level: string(graph.ViewDir), Sync: graph.SyncSkip,
	})
	if err != nil {
		return "", nil, false, fmt.Errorf("codegraph view %s: %w", repo, err)
	}
	body, kw := renderGenericRepoView(repo, snap, viewRes.View)
	return body, kw, false, nil
}

func layerMapKeywords(ctx context.Context, svc *Service, root, repo string) []string {
	kw := []string{"codegraph", "architecture", "layers", "packages", "structure", "dependencies", repo}
	res, err := svc.Query(ctx, graph.Query{Root: root, Op: graph.OpView, Level: string(graph.ViewLayer), Sync: graph.SyncSkip})
	if err == nil && res.View != nil {
		for _, g := range res.View.Groups {
			kw = appendMapKeyword(kw, g.Name)
		}
	}
	return kw
}

func renderGenericRepoView(repo string, snap graph.Snapshot, view *graph.View) (string, []string) {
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
	for _, g := range groups[:min(len(groups), maxMapGroups)] {
		fmt.Fprintf(&b, "- `%s` — %d files, %d lines\n", g.Name, g.Files, g.Lines)
		kw = appendMapKeyword(kw, filepath.Base(g.Name))
	}
	if len(view.Edges) > 0 {
		edges := slices.Clone(view.Edges)
		slices.SortFunc(edges, func(a, b graph.GroupEdge) int {
			return cmp.Or(cmp.Compare(b.Sites, a.Sites), cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To))
		})
		b.WriteString("\n## Top Dependencies\n\n")
		for _, e := range edges[:min(len(edges), maxMapEdges)] {
			fmt.Fprintf(&b, "- `%s` -> `%s` (%d imports)\n", e.From, e.To, max(e.Sites, e.Packages))
		}
	}
	return b.String(), kw
}

func appendMapKeyword(dst []string, word string) []string {
	w := strings.ToLower(strings.TrimSpace(word))
	if w == "" || w == "." || len(dst) >= maxMapKW || slices.Contains(dst, w) {
		return dst
	}
	return append(dst, w)
}

func formatRepoMapNote(repo string, snap graph.Snapshot, keywords []string, body string) string {
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "name: %q\n", "codegraph-"+repo)
	fmt.Fprintf(&b, "description: %q\n",
		fmt.Sprintf("Codebase architecture, packages, layers, and dependency map for %s (%d packages, %d files)",
			repo, snap.Packages, snap.Files))
	b.WriteString("metadata:\n  schema: 1\n  type: reference\n")
	fmt.Fprintf(&b, "  repo: %q\n", repo)
	b.WriteString("  tags: [codegraph, architecture, layers, structure]\n")
	quoted := make([]string, len(keywords))
	for i, k := range keywords {
		quoted[i] = fmt.Sprintf("%q", k)
	}
	fmt.Fprintf(&b, "  keywords: [%s]\n---\n\n", strings.Join(quoted, ", "))
	fmt.Fprintf(&b, "# Codegraph Map: %s\n\n%s", repo, body)
	if !strings.HasSuffix(body, "\n") {
		b.WriteByte('\n')
	}
	return b.String()
}
