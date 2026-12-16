package tree

import (
	"path/filepath"
	"slices"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// Node.Root is derived because subagents.Trace has no root field; Trace retains the authored parent and work IDs.
type Node struct {
	Dispatch *subagents.Dispatch `json:"dispatch"`
	Root     ids.DispatchID      `json:"root"`
	Depth    int                 `json:"depth"`
	Children []*Node             `json:"children,omitempty"`
}

type Group struct {
	Run   ids.RunID `json:"run,omitempty"`
	Roots []*Node   `json:"roots"`
}

type Tree struct {
	Schema int     `json:"schema"`
	Groups []Group `json:"groups"`
	Issues []Issue `json:"issues,omitempty"`
}

// Build never hides a readable dispatch because its parent is missing, cyclic or belongs to another run.
func Build(result ReadResult) Tree {
	tree := Tree{Schema: 1, Groups: []Group{}, Issues: slices.Clone(result.Issues)}
	records := result.Records
	if !slices.IsSortedFunc(records, compareRecords) {
		records = slices.Clone(records)
		slices.SortFunc(records, compareRecords)
	}
	nodes := make([]*Node, 0, len(records))
	byID := make(map[ids.DispatchID]int, len(records))
	files := make([]string, 0, len(records))
	for _, record := range records {
		if record.Dispatch == nil {
			tree.Issues = append(tree.Issues, Issue{File: record.File, Reason: record.Error})
			continue
		}
		if _, exists := byID[record.Dispatch.ID]; exists {
			tree.Issues = append(tree.Issues, Issue{File: record.File, Reason: "duplicate dispatch ID"})
		}
		byID[record.Dispatch.ID] = len(nodes)
		nodes = append(nodes, &Node{Dispatch: record.Dispatch})
		files = append(files, record.File)
	}
	parents := linkParents(nodes, byID, files, &tree)
	breakCycles(parents, files, &tree)
	assemble(nodes, parents, &tree)
	return tree
}

func linkParents(nodes []*Node, byID map[ids.DispatchID]int, files []string, tree *Tree) []int {
	parents := make([]int, len(nodes))
	for i, node := range nodes {
		parents[i] = -1
		parentID := node.Dispatch.Trace.Parent
		if parentID == "" {
			continue
		}
		parent, ok := byID[parentID]
		if !ok {
			tree.Issues = append(tree.Issues, Issue{File: files[i], Reason: "parent record is missing"})
			continue
		}
		if nodes[parent].Dispatch.Trace.Run != node.Dispatch.Trace.Run {
			tree.Issues = append(tree.Issues, Issue{File: files[i], Reason: "parent belongs to a different run group"})
			continue
		}
		parents[i] = parent
	}
	return parents
}

func breakCycles(parents []int, files []string, tree *Tree) {
	state := make([]uint8, len(parents))
	for start := range parents {
		if state[start] != 0 {
			continue
		}
		path := []int{}
		current := start
		for current >= 0 && state[current] == 0 {
			state[current] = 1
			path = append(path, current)
			current = parents[current]
		}
		if current >= 0 && state[current] == 1 {
			parents[current] = -1
			tree.Issues = append(tree.Issues, Issue{File: files[current], Reason: "parent cycle; edge omitted"})
		}
		for _, index := range path {
			state[index] = 2
		}
	}
}

func assemble(nodes []*Node, parents []int, tree *Tree) {
	groups := make(map[ids.RunID]int)
	for i, node := range nodes {
		run := node.Dispatch.Trace.Run
		group, ok := groups[run]
		if !ok {
			group = len(tree.Groups)
			groups[run] = group
			tree.Groups = append(tree.Groups, Group{Run: run, Roots: []*Node{}})
		}
		if parent := parents[i]; parent >= 0 {
			nodes[parent].Children = append(nodes[parent].Children, node)
		} else {
			tree.Groups[group].Roots = append(tree.Groups[group].Roots, node)
		}
	}
	for _, group := range tree.Groups {
		setRoots(group.Roots)
	}
}

// Filter returns a copy holding the rows keep accepts with their whole subtrees, plus the ancestors that lead to them.
func Filter(tree Tree, keep func(*subagents.Dispatch) bool) Tree {
	out := Tree{Schema: tree.Schema, Groups: []Group{}, Issues: slices.Clone(tree.Issues)}
	for _, group := range tree.Groups {
		roots := filterNodes(group.Roots, keep)
		if len(roots) > 0 {
			out.Groups = append(out.Groups, Group{Run: group.Run, Roots: roots})
		}
	}
	return out
}

func filterNodes(nodes []*Node, keep func(*subagents.Dispatch) bool) []*Node {
	var out []*Node
	for _, node := range nodes {
		if keep(node.Dispatch) {
			out = append(out, node)
			continue
		}
		if children := filterNodes(node.Children, keep); len(children) > 0 {
			kept := *node
			kept.Children = children
			out = append(out, &kept)
		}
	}
	return out
}

func setRoots(roots []*Node) {
	queue := slices.Clone(roots)
	for _, root := range roots {
		root.Root = root.Dispatch.ID
	}
	for i := 0; i < len(queue); i++ {
		node := queue[i]
		for _, child := range node.Children {
			child.Root, child.Depth = node.Root, node.Depth+1
			queue = append(queue, child)
		}
	}
}

const (
	noRepository = "no repository"
	noSession    = "no session"
)

// sessionBlock is the dispatch trees one owner session started in one repository.
type sessionBlock struct {
	label string
	roots []*Node
}

type repoBlock struct {
	name     string
	sessions []*sessionBlock
}

// blocks groups the roots by repository then owner session, each in the order first seen; a subtree follows its root.
func blocks(t Tree) []*repoBlock {
	var repos []*repoBlock
	byRepo := map[string]*repoBlock{}
	bySession := map[[2]string]*sessionBlock{}
	names := map[string]string{}
	for _, group := range t.Groups {
		for _, root := range group.Roots {
			if root == nil || root.Dispatch == nil {
				continue
			}
			name := repoNameOf(root.Dispatch.CWD, names)
			repo, ok := byRepo[name]
			if !ok {
				repo = &repoBlock{name: name}
				byRepo[name] = repo
				repos = append(repos, repo)
			}
			key := [2]string{name, root.Dispatch.Owner}
			session, ok := bySession[key]
			if !ok {
				session = &sessionBlock{label: sessionLabel(root.Dispatch.Owner)}
				bySession[key] = session
				repo.sessions = append(repo.sessions, session)
			}
			session.roots = append(session.roots, root)
		}
	}
	return repos
}

// repoNameOf names cwd's repository, by ~/worktrees/<repo>/<lane> once either is removed; names caches disk reads.
func repoNameOf(cwd string, names map[string]string) string {
	if cwd == "" {
		return noRepository
	}
	if name, ok := names[cwd]; ok {
		return name
	}
	name := noRepository
	root, err := paths.RepoRoot(cwd)
	if err == nil {
		_, err = paths.GitCommonDir(root)
	}
	if err == nil {
		name = field(paths.RepoName(root))
	} else if lanes := filepath.Dir(filepath.Dir(cwd)); filepath.Base(lanes) == "worktrees" {
		name = field(filepath.Base(filepath.Dir(cwd)))
	}
	names[cwd] = name
	return name
}

func sessionLabel(owner string) string {
	if owner == "" {
		return noSession
	}
	runes := []rune(field(owner))
	return "session " + string(runes[:min(8, len(runes))])
}
