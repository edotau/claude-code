package contract

import (
	"fmt"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
)

// FleetCounts counts membership cumulatively; a returned child is finished even before the owner closes it.
type FleetCounts struct {
	Joined   int `json:"joined"`
	Running  int `json:"running"`
	Finished int `json:"finished"`
}

// JoinResult distinguishes an unjoined child at capacity from an I/O failure; callers choose what to do next.
type JoinResult struct {
	Joined bool            `json:"joined"`
	Reason string          `json:"reason,omitempty"`
	Limit  *meter.LimitHit `json:"limit,omitempty"`
	Counts FleetCounts     `json:"counts"`
}

// Join changes only the owner's membership list, avoiding a partially committed two-file update.
func (s *Store) Join(owner, child ids.ContractID) (JoinResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.read(owner)
	if err != nil {
		return JoinResult{}, err
	}
	if err := requireState(c, status.ContractWorking, status.ContractWorking); err != nil {
		return JoinResult{}, err
	}
	counts, err := s.counts(c)
	if err != nil {
		return JoinResult{}, err
	}
	out := JoinResult{Counts: counts}
	if c.Owner.Role != RoleOwner {
		out.Reason = "a fleet member cannot sub-contract"
		return out, nil
	}
	if slices.Contains(c.Children, child) {
		out.Joined, out.Reason = true, "already joined"
		return out, nil
	}
	if c.Limits.MaxLeaves > 0 && counts.Joined >= c.Limits.MaxLeaves {
		out.Reason = "leaves limit reached"
		out.Limit = &meter.LimitHit{Budget: meter.BudgetLeaves, Limit: int64(c.Limits.MaxLeaves),
			Observed: int64(counts.Joined + 1), Unit: meter.BudgetLeaves.Unit(), Reason: out.Reason, At: time.Now().UTC()}
		return out, nil
	}
	return s.joinChild(c, child, out)
}

func (s *Store) joinChild(owner Contract, id ids.ContractID, out JoinResult) (JoinResult, error) {
	child, err := s.read(id)
	if err != nil {
		return out, err
	}
	if child.Parent != owner.ID || child.Owner.Role != RoleFleet || child.ID == owner.ID {
		return out, fmt.Errorf("contract %s is not a fleet child of %s", id, owner.ID)
	}
	owner.Children = append(owner.Children, id)
	if err := s.write(owner); err != nil {
		return out, err
	}
	out.Joined = true
	out.Counts.add(child.State)
	return out, nil
}

// Counts derives progress from child records, so reopening cannot leave cached counters stale.
func (s *Store) Counts(owner ids.ContractID) (FleetCounts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.read(owner)
	if err != nil {
		return FleetCounts{}, err
	}
	return s.counts(c)
}

func (s *Store) counts(c Contract) (FleetCounts, error) {
	var counts FleetCounts
	for _, id := range c.Children {
		child, err := s.read(id)
		if err != nil {
			return counts, err
		}
		if child.Parent != c.ID || child.Owner.Role != RoleFleet {
			return counts, fmt.Errorf("contract %s is not a fleet child of %s", id, c.ID)
		}
		counts.add(child.State)
	}
	return counts, nil
}

func (c *FleetCounts) add(state status.ContractState) {
	c.Joined++
	switch state {
	case status.ContractWorking:
		c.Running++
	case status.ContractVerified, status.ContractClosed, status.ContractFailed:
		c.Finished++
	}
}
