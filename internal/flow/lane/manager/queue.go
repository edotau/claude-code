package manager

import (
	"context"
	"fmt"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
)

// Enqueue CAS-creates a queue ref for the branch tip, never waiting or needing a review verdict; Commit edits first.
func Enqueue(ctx context.Context, repo, lane string) (refs.QueueEntry, error) {
	name := ids.LaneName(lane)
	record, _, ok, err := Load(ctx, repo, name)
	if err != nil {
		return refs.QueueEntry{}, err
	}
	if !ok {
		return refs.QueueEntry{}, fmt.Errorf("enqueue %s: lane has no metadata ref %s", lane, MetaRef(name))
	}
	tip, err := gitx.RevParse(ctx, repo, "refs/heads/"+record.Branch+"^{commit}")
	if err != nil {
		return refs.QueueEntry{}, err
	}
	landed, err := gitx.IsAncestor(ctx, repo, tip, "refs/heads/"+record.Target)
	if err != nil {
		return refs.QueueEntry{}, err
	}
	if landed {
		return refs.QueueEntry{}, fmt.Errorf("enqueue %s: tip %s is already on %s", lane, tip, record.Target)
	}
	ref, err := refs.Enqueue(ctx, repo, record.Target, name, tip, time.Now())
	return refs.QueueEntry{Ref: ref, TipOID: tip}, err
}
