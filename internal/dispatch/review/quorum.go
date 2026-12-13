package review

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

func shardCoverage(cfg Config, judgments []Judgment) []subagents.ShardCoverage {
	indices := make(map[string]int)
	var rows []subagents.ShardCoverage
	for _, judgment := range judgments {
		index, exists := indices[judgment.Shard]
		if !exists {
			index = len(rows)
			indices[judgment.Shard] = index
			rows = append(rows, subagents.ShardCoverage{Shard: judgment.Shard, Required: max(1, cfg.Quorum), Quorum: cfg.Quorum > 0})
		}
		row := &rows[index]
		row.Scheduled++
		if cfg.RequireAll {
			row.Required = max(row.Scheduled, cfg.Requested)
		}
		switch judgment.Status {
		case status.ReviewerHedged:
			row.Hedged++
		case status.ReviewerJudged:
			family := NormalizeFamily(judgment.Family)
			if family != "" && !slices.Contains(row.Families, family) {
				row.Families = append(row.Families, family)
			}
			if judgment.Lens != "" && !slices.Contains(row.Lenses, judgment.Lens) {
				row.Lenses = append(row.Lenses, judgment.Lens)
			}
		default:
			row.Failed++
		}
	}
	return rows
}

func testAdvisories(diffs []gitx.FileDiff) []string {
	var notes []string
	for _, diff := range diffs {
		if len(notes) >= 32 {
			break
		}
		name := cmp.Or(diff.NewPath, diff.OldPath)
		if !analyze.TestSource(name) {
			continue
		}
		if diff.NewPath == "" {
			notes = append(notes, name+": test file removed; check replacement coverage")
		}
		for _, hunk := range diff.Hunks {
			removed, skips := testChanges(hunk.Lines)
			if removed > 0 || skips > 0 {
				notes = append(notes, fmt.Sprintf("%s:%d: check coverage (%d fewer test/assertion lines, %d new skips)",
					name, max(1, hunk.NewStart), max(0, removed), max(0, skips)))
			}
			if len(notes) >= 32 {
				return notes[:32]
			}
		}
	}
	return notes
}

func testChanges(lines []string) (removed, skips int) {
	for _, line := range lines {
		if len(line) < 2 || line[0] != '+' && line[0] != '-' {
			continue
		}
		sign := 1
		if line[0] == '-' {
			sign = -1
		}
		checks, skipped := analyze.TestSignals(line[1:])
		removed -= sign * checks
		skips += sign * skipped
	}
	return removed, skips
}
