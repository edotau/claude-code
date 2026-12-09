package instruction

import (
	"context"
	"sort"
)

// Core returns the core-tier sections the manifest marks always-on, so a window loads its rules once at start.
func (idx *Index) Core(ctx context.Context, budget Budget, exclude []SectionID) (Result, error) {
	if budget.Bytes <= 0 {
		b, err := idx.budget(Request{For: ForPrompt})
		if err != nil {
			return Result{}, err
		}
		budget = b
	}
	if !idx.manifest.Enabled || budget.Bytes == 0 {
		return Result{Budget: budget}, nil
	}
	hits, err := idx.coreHits(ctx, "", exclude)
	if err != nil {
		return Result{Budget: budget}, err
	}
	return pack(hits, budget), nil
}

// CoreIDs returns every in-scope core-tier section id in manifest order without truncating to a prompt byte budget.
func (idx *Index) CoreIDs(ctx context.Context, workdir string) ([]SectionID, error) {
	if !idx.manifest.Enabled {
		return nil, nil
	}
	hits, err := idx.coreHits(ctx, workdir, nil)
	if err != nil {
		return nil, err
	}
	ids := make([]SectionID, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.Section.ID)
	}
	return ids, nil
}

// coreHits lists every section, applies the manifest policy as rank does, and keeps the core tier in source order.
func (idx *Index) coreHits(ctx context.Context, workdir string, exclude []SectionID) ([]Hit, error) {
	// The row number rides in the score column so collect can scan it and the file order survives the map.
	rows, err := idx.db.QueryContext(ctx, `SELECT `+sectionColumns+`, CAST(s.num AS REAL) FROM instruction_sections s`)
	if err != nil {
		return nil, err
	}
	candidates := map[SectionID]Hit{}
	if err := collect(rows, candidates, false, true); err != nil {
		return nil, err
	}
	excluded := make(map[SectionID]bool, len(exclude))
	for _, id := range exclude {
		excluded[id] = true
	}
	var hits []Hit
	for _, hit := range candidates {
		s, keep := idx.policy(hit.Section)
		if !keep || excluded[s.ID] || s.Tier != TierCore {
			continue
		}
		if workdir != "" && !idx.inScope(s, workdir) {
			continue
		}
		hit.Section, hit.Reason = s, "core"
		hits = append(hits, hit)
	}
	idx.sortCore(hits)
	for i := range hits {
		hits[i].Score = 0
	}
	return hits, nil
}

// sortCore orders by manifest source glob order, higher priority first, source path, and original file row order.
func (idx *Index) sortCore(hits []Hit) {
	sources := idx.manifest.Sources
	if len(sources) == 0 {
		sources = defaultSources
	}
	spec := func(src SourcePath) int {
		for i, s := range sources {
			if globMatch(s.Glob, string(src)) {
				return i
			}
		}
		return len(sources)
	}
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i].Section.Source, hits[j].Section.Source
		if sa, sb := spec(a), spec(b); sa != sb {
			return sa < sb
		}
		if pi, pj := hits[i].Section.Priority, hits[j].Section.Priority; pi != pj {
			return pi > pj
		}
		if a != b {
			return a < b
		}
		return hits[i].Score < hits[j].Score
	})
}
