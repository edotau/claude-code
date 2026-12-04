package contract

import (
	"fmt"
	"slices"

	"github.com/edotau/claude-code/internal/core/ids"
)

func validateRecord(c Contract) error {
	for _, validate := range []func(Contract) error{
		validateIdentity, validateParent, validateAgreement, validateHolders, validateChildren,
	} {
		if err := validate(c); err != nil {
			return err
		}
	}
	if c.Limits.MaxLeaves < 0 || c.Limits.MaxDepth < 0 || c.Limits.MaxTokens < 0 {
		return fmt.Errorf("contract %s has a negative leaves, depth or tokens limit", c.ID)
	}
	return nil
}

func validateIdentity(c Contract) error {
	switch {
	case c.Schema != SchemaVersion:
		return fmt.Errorf("contract schema must be %d", SchemaVersion)
	case !c.ID.IsValid() || c.Trace.Dispatch != c.ID.Dispatch():
		return fmt.Errorf("contract id %q must equal its original owner dispatch %q", c.ID, c.Trace.Dispatch)
	case !c.State.IsValid():
		return fmt.Errorf("unknown contract state %q", c.State)
	case c.Owner.Role != RoleOwner && c.Owner.Role != RoleFleet:
		return fmt.Errorf("unknown contract role %q", c.Owner.Role)
	}
	return nil
}

func validateParent(c Contract) error {
	if c.Parent != "" && (!c.Parent.IsValid() || c.Parent == c.ID || c.Trace.Parent != c.Parent.Dispatch()) {
		return fmt.Errorf("contract %s has inconsistent parent %q", c.ID, c.Parent)
	}
	if c.Owner.Role == RoleFleet && c.Parent == "" {
		return fmt.Errorf("fleet contract %s needs a parent", c.ID)
	}
	return nil
}

func validateHolders(c Contract) error {
	if len(c.Holders) < 1 || len(c.Holders) > 2 || c.Holders[0] != c.ID.Dispatch() {
		return fmt.Errorf("contract %s needs its original owner and at most one replacement holder", c.ID)
	}
	for i, holder := range c.Holders {
		if !holder.IsValid() || slices.Contains(c.Holders[:i], holder) {
			return fmt.Errorf("invalid or duplicate holder %q", holder)
		}
	}
	return nil
}

func validateChildren(c Contract) error {
	for i, child := range c.Children {
		if !child.IsValid() || child == c.ID || slices.Contains(c.Children[:i], child) {
			return fmt.Errorf("invalid or duplicate child %q", child)
		}
	}
	return nil
}

func validateAgreement(c Contract) error {
	switch c.Scope.Kind {
	case KindFunction, KindTestRepair, KindFile, KindTask:
	default:
		return fmt.Errorf("unknown contract kind %q", c.Scope.Kind)
	}
	for _, term := range c.Terms {
		if term.When() == "" {
			return fmt.Errorf("unknown contract term %q", term)
		}
	}
	return nil
}

func validateHolder(c Contract, holder ids.DispatchID) error {
	if !holder.IsValid() || slices.Contains(c.Holders, holder) {
		return fmt.Errorf("replacement holder %q must be a new valid dispatch", holder)
	}
	return nil
}

func validReason(reason FailReason) bool {
	switch reason {
	case FailLimit, FailTerm, FailOwnerDead, FailCanceled, FailDeadline, FailUnreadable:
		return true
	}
	return false
}
