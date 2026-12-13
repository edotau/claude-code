package lane

import (
	"context"
	"fmt"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// Enqueue CAS-creates a queue ref for the branch tip, never waiting or needing a review verdict; Commit edits first.
func Enqueue(ctx context.Context, repo, slug string) (gitx.QueueEntry, error) {
	return enqueueTip(ctx, repo, slug, "", nil)
}

func enqueueTip(ctx context.Context, repo, slug, expected string, before func(string) error) (gitx.QueueEntry, error) {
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
	if expected != "" && tip != expected {
		return gitx.QueueEntry{}, fmt.Errorf("enqueue %s: lane moved from %s to %s", slug, expected, tip)
	}
	landed, err := gitx.IsAncestor(ctx, repo, tip, "refs/heads/"+record.Target)
	if err != nil {
		return gitx.QueueEntry{}, err
	}
	if landed {
		return gitx.QueueEntry{}, fmt.Errorf("enqueue %s: tip %s is already on %s", slug, tip, record.Target)
	}
	if before != nil {
		if err := before(tip); err != nil {
			return gitx.QueueEntry{}, err
		}
	}
	ref, err := gitx.Enqueue(ctx, repo, record.Target, name, tip, time.Now())
	return gitx.QueueEntry{Ref: ref, TipOID: tip}, err
}
