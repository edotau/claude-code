package refs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
)

// enqueueTries bounds retries when two lanes pick the same nanosecond for the same target.
const enqueueTries = 8

// QueueEntry is one queued lane tip in enqueue order.
type QueueEntry struct {
	Ref    ids.QueueRef `json:"ref"`
	TipOID string       `json:"tip_oid"`
}

// Parents is the payload of a lane's parent ref: the lanes it is stacked on.
type Parents struct {
	Schema  int            `json:"schema"`
	Parents []ids.LaneName `json:"parents"`
}

// QueueRefFor builds the land-queue ref for lane onto target at the given time.
func QueueRefFor(target string, lane ids.LaneName, at time.Time) ids.QueueRef {
	return ids.QueueRef(fmt.Sprintf("%s%s/%020d-%s", QueuePrefix, target, at.UnixNano(), lane))
}

// Enqueue creates a queue ref naming tipOID, bumping the timestamp on collision without waiting.
func Enqueue(ctx context.Context, repoRoot, target string, lane ids.LaneName, tipOID string,
	at time.Time) (ids.QueueRef, error) {
	if !lane.IsValid() {
		return "", fmt.Errorf("enqueue: invalid lane name %q", lane)
	}
	if target == "" || strings.HasPrefix(target, "refs/") {
		return "", fmt.Errorf("enqueue %s: want a short target branch, got %q", lane, target)
	}
	for try := range enqueueTries {
		ref := QueueRefFor(target, lane, at.Add(time.Duration(try)))
		if !ref.IsValid() {
			return "", fmt.Errorf("enqueue %s: built invalid queue ref %q", lane, ref)
		}
		err := CASUpdate(ctx, repoRoot, string(ref), tipOID, "")
		if err == nil {
			return ref, nil
		}
		if !errors.Is(err, ErrStale) {
			return "", err
		}
	}
	return "", fmt.Errorf("enqueue %s onto %s: %d timestamp collisions", lane, target, enqueueTries)
}

// ListQueue returns target's queued tips oldest first, skipping refs under nested targets such as "<target>/x".
func ListQueue(ctx context.Context, repoRoot, target string) ([]QueueEntry, error) {
	entries, err := ListRefs(ctx, repoRoot, QueuePrefix+target+"/")
	if err != nil {
		return nil, err
	}
	var queue []QueueEntry
	for name, oid := range entries {
		ref := ids.QueueRef(name)
		if ref.IsValid() && ref.Target() == target {
			queue = append(queue, QueueEntry{Ref: ref, TipOID: oid})
		}
	}
	slices.SortFunc(queue, func(a, b QueueEntry) int { return strings.Compare(string(a.Ref), string(b.Ref)) })
	return queue, nil
}

// Dequeue removes a queue ref only while it still names tipOID, so a re-queued tip is never dropped.
func Dequeue(ctx context.Context, repoRoot string, ref ids.QueueRef, tipOID string) error {
	if !ref.IsValid() {
		return fmt.Errorf("dequeue: invalid queue ref %q", ref)
	}
	return CASDelete(ctx, repoRoot, string(ref), tipOID)
}

// WriteParents records the lanes lane is stacked on, replacing the value read as oldSHA ("" to create).
func WriteParents(ctx context.Context, repoRoot string, lane ids.LaneName, parents []ids.LaneName,
	oldSHA string) (string, error) {
	if !lane.IsValid() {
		return "", fmt.Errorf("write parents: invalid lane name %q", lane)
	}
	for _, parent := range parents {
		if !parent.IsValid() || parent == lane {
			return "", fmt.Errorf("write parents of %s: invalid parent %q", lane, parent)
		}
	}
	payload, err := marshalSorted(Parents{Schema: 1, Parents: parents})
	if err != nil {
		return "", err
	}
	return WriteJSON(ctx, repoRoot, ParentRef(lane), payload, oldSHA)
}

// ReadParents returns the lanes lane is stacked on and the ref's current object name for a later CAS.
func ReadParents(ctx context.Context, repoRoot string, lane ids.LaneName) (Parents, string, error) {
	var parents Parents
	oid, _, err := ReadJSON(ctx, repoRoot, ParentRef(lane), &parents)
	return parents, oid, err
}

// WriteQueue stores a JSON queue record under the caller's lexically ordered sequence key.
func WriteQueue(ctx context.Context, repo, sequence string, payload any, oldSHA string) (string, error) {
	if sequence == "" || strings.Contains(sequence, "/") {
		return "", fmt.Errorf("invalid queue sequence %q", sequence)
	}
	return WriteJSON(ctx, repo, "refs/lanes-queue/"+sequence, payload, oldSHA)
}

func marshalSorted(p Parents) ([]byte, error) {
	p.Parents = slices.Clone(p.Parents)
	slices.Sort(p.Parents)
	p.Parents = slices.Compact(p.Parents)
	return marshalJSON(p)
}
