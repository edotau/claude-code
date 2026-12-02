// Package hook runs 3-tier project lifecycle hooks for lanes.
package hook

import "time"

// Event names a lifecycle hook point; it is also the hook executable's file name.
type Event string

// Lifecycle events.
const (
	PreCreate  Event = "pre-create"
	PostCreate Event = "post-create"
	PreMerge   Event = "pre-merge"
	PostMerge  Event = "post-merge"
	PreRemove  Event = "pre-remove"
	PostRemove Event = "post-remove"
)

// DefaultSync reports whether callers should wait for the hook: true for pre-*, false for post-*.
func (e Event) DefaultSync() bool {
	switch e {
	case PreCreate, PreMerge, PreRemove:
		return true
	}
	return false
}

// DefaultTimeout is the run limit applied when the caller's context has no deadline.
func (e Event) DefaultTimeout() time.Duration {
	switch e {
	case PreCreate, PreRemove:
		return 10 * time.Second
	case PreMerge:
		return 5 * time.Minute
	}
	return 60 * time.Second
}
