package contract

import (
	"fmt"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// TransitionError exposes both states without requiring callers to parse the diagnostic.
type TransitionError struct {
	From   status.ContractState
	To     status.ContractState
	Reason string
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("contract transition %s -> %s: %s", e.From, e.To, e.Reason)
}

func requireState(c Contract, from, to status.ContractState) error {
	if c.State != from {
		return &TransitionError{From: c.State, To: to, Reason: "requires " + string(from)}
	}
	return nil
}

func (s *Store) Start(id ids.ContractID) (Contract, error) {
	return s.update(id, func(c *Contract) error {
		if err := requireState(*c, status.ContractOpened, status.ContractWorking); err != nil {
			return err
		}
		c.State = status.ContractWorking
		return nil
	})
}

// Verify records the return-time evidence, leaving its acceptance policy to the owning session.
func (s *Store) Verify(id ids.ContractID, handback subagents.Handback, checks []subagents.Check) (Contract, error) {
	return s.update(id, func(c *Contract) error {
		if err := requireState(*c, status.ContractWorking, status.ContractVerified); err != nil {
			return err
		}
		if !handback.Status.IsValid() {
			return fmt.Errorf("unknown handback status %q", handback.Status)
		}
		for _, check := range checks {
			if !check.Verdict.IsValid() {
				return fmt.Errorf("unknown check verdict %q", check.Verdict)
			}
		}
		c.Handback = &handback
		c.Records = append(c.Records, checks...)
		c.State = status.ContractVerified
		return nil
	})
}

// Close is an owner-session operation; it never infers owner acceptance from the dispatch's own handback.
func (s *Store) Close(id ids.ContractID, result subagents.Handback) (Contract, error) {
	return s.update(id, func(c *Contract) error {
		if err := requireState(*c, status.ContractVerified, status.ContractClosed); err != nil {
			return err
		}
		if !result.Status.IsValid() {
			return fmt.Errorf("unknown result status %q", result.Status)
		}
		c.Result = &result
		c.State = status.ContractClosed
		return nil
	})
}

func (s *Store) Fail(id ids.ContractID, reason FailReason) (Contract, error) {
	return s.update(id, func(c *Contract) error {
		if c.State.Terminal() {
			return &TransitionError{From: c.State, To: status.ContractFailed, Reason: "already terminal"}
		}
		if !validReason(reason) {
			return fmt.Errorf("unknown contract failure reason %q", reason)
		}
		c.Failed, c.State = reason, status.ContractFailed
		return nil
	})
}

// Reassign preserves the contract's original identity and persists the one-replacement allowance in Holders.
func (s *Store) Reassign(id ids.ContractID, holder ids.DispatchID) (Contract, error) {
	return s.update(id, func(c *Contract) error {
		if err := requireState(*c, status.ContractWorking, status.ContractWorking); err != nil {
			return err
		}
		if len(c.Holders) == 2 {
			return &TransitionError{From: c.State, To: c.State, Reason: "already reassigned once"}
		}
		if err := validateHolder(*c, holder); err != nil {
			return err
		}
		c.Holders = append(c.Holders, holder)
		return nil
	})
}
