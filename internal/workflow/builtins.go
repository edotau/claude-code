package workflow

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// StringList decodes either a JSON string array or a comma-separated string.
type StringList []string

// UnmarshalJSON accepts a JSON string array or a single comma-separated string.
func (s *StringList) UnmarshalJSON(data []byte) error {
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		*s = arr
		return nil
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	*s = out
	return nil
}

// NonNil returns an empty slice when s is nil so JSON marshals [] instead of null.
func NonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// RepoRoot returns root when non-blank, otherwise resolves the current repository root.
func RepoRoot(root string) (string, error) {
	if strings.TrimSpace(root) != "" {
		return root, nil
	}
	return paths.RepoRoot("")
}

type graphSplitIn struct {
	Root     string     `json:"root"`
	Paths    StringList `json:"paths"`
	Targets  StringList `json:"targets"`
	By       string     `json:"by"`
	MaxParts int        `json:"max_parts"`
	MaxWaves int        `json:"max_waves"`
}

type graphSplitOut struct {
	Waves          int          `json:"waves"`
	IntraWaveEdges int          `json:"intra_wave_edges"`
	Parts          []graph.Part `json:"parts"`
	Slices         []Slice      `json:"slices"`
}

type graphImpactIn struct {
	Root    string     `json:"root"`
	Targets StringList `json:"targets"`
	Depth   int        `json:"depth"`
	Tests   bool       `json:"tests"`
}

type graphImpactOut struct {
	Hits       []graph.Hit `json:"hits"`
	Unresolved []string    `json:"unresolved,omitempty"`
	Notes      []string    `json:"notes,omitempty"`
}

type graphOverlapsIn struct {
	Root  string           `json:"root"`
	Tasks []graph.TaskOwns `json:"tasks"`
}

type graphOverlapsOut struct {
	Overlaps []graph.Overlap `json:"overlaps"`
	Count    int             `json:"count"`
}

type graphCheckIn struct {
	Root   string `json:"root"`
	Rules  string `json:"rules"`
	Waived bool   `json:"waived"`
}

type graphCheckOut struct {
	Passed     bool              `json:"passed"`
	Violations []graph.Violation `json:"violations,omitempty"`
	Waived     int               `json:"waived"`
}

type graphChunksIn struct {
	Root        string     `json:"root"`
	Targets     StringList `json:"targets"`
	TargetLines int        `json:"target_lines"`
}

type graphChunksOut struct {
	Chunks []graph.Chunk `json:"chunks"`
	Count  int           `json:"count"`
}

// RegisterGraphBuiltins binds the codegraph workflow builtins onto reg using q.
func RegisterGraphBuiltins(reg *Registry, q graph.Querier) {
	RegisterTyped(reg, "graph.split", "partition repository scope into wave-ordered disjoint parts",
		func(ctx context.Context, in graphSplitIn) (graphSplitOut, error) {
			root, err := RepoRoot(in.Root)
			if err != nil {
				return graphSplitOut{}, err
			}
			targets := in.Targets
			if len(targets) == 0 {
				targets = in.Paths
			}
			res, err := q.Query(ctx, graph.Query{
				Op: graph.OpSplit, Root: root, Targets: targets,
				By: graph.SplitBy(in.By), MaxParts: in.MaxParts, MaxWaves: in.MaxWaves,
			}.Normalized())
			if err != nil {
				return graphSplitOut{}, err
			}
			return buildSplitOut(res.Split), nil
		})
	RegisterTyped(reg, "graph.impact", "compute blast radius hits for target files or symbols",
		func(ctx context.Context, in graphImpactIn) (graphImpactOut, error) {
			root, err := RepoRoot(in.Root)
			if err != nil {
				return graphImpactOut{}, err
			}
			res, err := q.Query(ctx, graph.Query{
				Op: graph.OpImpact, Root: root, Targets: in.Targets, Depth: in.Depth, Tests: in.Tests,
			}.Normalized())
			if err != nil {
				return graphImpactOut{}, err
			}
			return graphImpactOut{Hits: NonNil(res.Hits), Unresolved: res.Unresolved, Notes: res.Notes}, nil
		})
	registerGraphCheckBuiltins(reg, q)
}

func buildSplitOut(sp *graph.Split) graphSplitOut {
	if sp == nil {
		return graphSplitOut{Parts: []graph.Part{}, Slices: []Slice{}}
	}
	parts := NonNil(sp.Parts)
	slices := make([]Slice, 0, len(parts))
	for _, part := range parts {
		slices = append(slices, Slice{
			Key:  string(part.ID),
			Owns: part.Owns,
			Input: map[string]any{
				"lane": string(part.ID), "wave": part.Wave, "owns": part.Owns, "packages": part.Packages,
			},
		})
	}
	return graphSplitOut{Waves: sp.Waves, IntraWaveEdges: sp.IntraWaveEdges, Parts: parts, Slices: slices}
}

func registerGraphCheckBuiltins(reg *Registry, q graph.Querier) {
	RegisterTyped(reg, "graph.overlaps", "detect import or call overlaps across candidate tasks",
		func(ctx context.Context, in graphOverlapsIn) (graphOverlapsOut, error) {
			root, err := RepoRoot(in.Root)
			if err != nil {
				return graphOverlapsOut{}, err
			}
			res, err := q.Query(ctx, graph.Query{Op: graph.OpOverlaps, Root: root, Tasks: in.Tasks}.Normalized())
			if err != nil {
				return graphOverlapsOut{}, err
			}
			ov := NonNil(res.Overlaps)
			return graphOverlapsOut{Overlaps: ov, Count: len(ov)}, nil
		})
	RegisterTyped(reg, "graph.check", "verify downward layer rules against layers.toml",
		func(ctx context.Context, in graphCheckIn) (graphCheckOut, error) {
			root, err := RepoRoot(in.Root)
			if err != nil {
				return graphCheckOut{}, err
			}
			res, err := q.Query(ctx, graph.Query{Op: graph.OpCheck, Root: root, Rules: in.Rules, Waived: in.Waived}.Normalized())
			if err != nil {
				return graphCheckOut{}, err
			}
			if res.Check == nil {
				return graphCheckOut{Passed: true}, nil
			}
			return graphCheckOut{Passed: len(res.Check.Violations) == 0, Violations: res.Check.Violations, Waived: res.Check.Waived}, nil
		})
	RegisterTyped(reg, "graph.chunks", "split source files into declaration-aligned scout chunks",
		func(ctx context.Context, in graphChunksIn) (graphChunksOut, error) {
			root, err := RepoRoot(in.Root)
			if err != nil {
				return graphChunksOut{}, err
			}
			res, err := q.Query(ctx, graph.Query{
				Op: graph.OpChunks, Root: root, Targets: in.Targets, TargetLines: in.TargetLines,
			}.Normalized())
			if err != nil {
				return graphChunksOut{}, err
			}
			ch := NonNil(res.Chunks)
			return graphChunksOut{Chunks: ch, Count: len(ch)}, nil
		})
}
