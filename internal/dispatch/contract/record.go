package contract

import (
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// Contract keeps agreement data separate from a dispatch attempt's completion.
type Contract struct {
	Schema        int                  `json:"schema"`
	TermPolicy    int                  `json:"term_policy,omitempty"`
	ID            ids.ContractID       `json:"id"`
	Trace         subagents.Trace      `json:"trace"`
	Parent        ids.ContractID       `json:"parent,omitempty"`
	Scope         Scope                `json:"scope"`
	Owner         Party                `json:"owner"`
	Terms         []Term               `json:"terms"`
	Limits        meter.BudgetSpec     `json:"limits"`
	Children      []ids.ContractID     `json:"children,omitempty"`
	Holders       []ids.DispatchID     `json:"holders"`
	Records       []subagents.Check    `json:"records,omitempty"`
	Result        *subagents.Handback  `json:"result,omitempty"`
	Handback      *subagents.Handback  `json:"handback,omitempty"`
	Failed        FailReason           `json:"failed,omitempty"`
	ExecutedTests bool                 `json:"executed_tests,omitempty"`
	State         status.ContractState `json:"state"`
}

// Scope keeps kind on the delivery unit, as in the catalog, rather than duplicating it on Contract.
type Scope struct {
	Unit   string       `json:"unit"`
	Kind   ContractKind `json:"kind"`
	Own    []string     `json:"own"`
	Verify string       `json:"verify,omitempty"`
	Report string       `json:"report,omitempty"`
}

// Party uses a contract role, not subagents.BriefRole, which describes a different dimension of work.
type Party struct {
	Role  Role           `json:"role"`
	Route route.Resolved `json:"route"`
	Tier  route.Tier     `json:"tier,omitempty"`
}

type ContractKind string

const (
	KindFunction   ContractKind = "function"
	KindTestRepair ContractKind = "test-repair"
	KindFile       ContractKind = "file"
	KindTask       ContractKind = "task"
)

type Role string

const (
	RoleOwner Role = "owner"
	RoleFleet Role = "fleet"
)

type Term string

const (
	TermLane        Term = "lane"
	TermProxy       Term = "proxy"
	TermLeaves      Term = "leaves"
	TermGate        Term = "gate"
	TermTests       Term = "tests"
	TermHandback    Term = "handback"
	TermReport      Term = "report"
	TermTick        Term = "tick"
	TermProxyClosed Term = "proxy-closed"
	TermLanded      Term = "landed"
)

type TermWhen string

const (
	WhenOpen   TermWhen = "open"
	WhenDuring TermWhen = "during"
	WhenReturn TermWhen = "return"
	WhenClose  TermWhen = "close"
)

// When keeps the fixed term schedule independent of whichever caller executes the checks.
func (t Term) When() TermWhen {
	switch t {
	case TermLane, TermProxy:
		return WhenOpen
	case TermLeaves:
		return WhenDuring
	case TermGate, TermTests, TermHandback, TermReport:
		return WhenReturn
	case TermTick, TermProxyClosed, TermLanded:
		return WhenClose
	}
	return ""
}

type FailReason string

const (
	FailLimit      FailReason = "limit"
	FailTerm       FailReason = "term"
	FailOwnerDead  FailReason = "owner-dead"
	FailCanceled   FailReason = "canceled"
	FailDeadline   FailReason = "deadline"
	FailUnreadable FailReason = "unreadable"
)
