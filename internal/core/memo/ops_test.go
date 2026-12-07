package memo_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/status"
)

func TestBatchAndCandidateValidation(t *testing.T) {
	batch := memo.Batch{
		ID:     "b1",
		Status: status.JobRunning,
		Ops:    []memo.Op{{Kind: memo.OpUpsert}, {Kind: memo.OpReindex}},
	}
	if !batch.IsValid() {
		t.Fatal("valid Batch rejected")
	}
	batch.Ops = append(batch.Ops, memo.Op{Kind: memo.OpKind("bad")})
	if batch.IsValid() {
		t.Fatal("Batch with invalid Op should be invalid")
	}

	cand := memo.Candidate{ID: "c1", Kind: memo.EntryGotcha, Text: "watch out"}
	if !cand.IsValid() || (memo.Candidate{ID: "c1", Kind: memo.EntryGotcha}).IsValid() {
		t.Fatal("Candidate.IsValid mismatch")
	}
}
