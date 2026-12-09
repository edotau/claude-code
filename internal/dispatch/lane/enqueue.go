package lane

import (
	"context"
	"fmt"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/dispatch/gitx"
)

// Enqueue CAS-creates a queue ref for the branch tip, never waiting or needing a review verdict; Commit edits first.
func Enqueue(ctx context.Context, repo, slug string) (gitx.QueueEntry, error) {
	name := ids.LaneName(slug)
	record, _, ok, err := Load(ctx, repo, name)
	if err != nil {
		return gitx.QueueEntry{}, err
	}
	if !ok {
		return gitx.QueueEntry{}, fmt.Errorf("enqueue %s: lane has no metadata ref %s", slug, MetaRef(name))
	}
	tip, err := gitx.RevParse(ctx, repo, "refs/heads/"+record.Branch+"^{commit}")
	if err != nil {
		return gitx.QueueEntry{}, err
	}
	landed, err := gitx.IsAncestor(ctx, repo, tip, "refs/heads/"+record.Target)
	if err != nil {
		return gitx.QueueEntry{}, err
	}
	if landed {
		return gitx.QueueEntry{}, fmt.Errorf("enqueue %s: tip %s is already on %s", slug, tip, record.Target)
	}
	ref, err := gitx.Enqueue(ctx, repo, record.Target, name, tip, time.Now())
	return gitx.QueueEntry{Ref: ref, TipOID: tip}, err
}
