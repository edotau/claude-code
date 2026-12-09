// Package scan gives a tool call its one verdict, from named gates; default-gate is the first and the minimum.
//
// Full deny is the owner's settings.json rows plus the list compiled into the binary (assets settings/deny.json).
package scan

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/core/event"
)

// DefaultGate is the bare-minimum gate: the allow, ask and deny lists of the owner's settings.json, nothing else.
const DefaultGate = "default-gate"

// Options names the config directory whose settings.json is the policy.
type Options struct {
	ConfigDir string
}

// check is a rule built into scan and named by a compiled entry; it returns its verdict and why, or "" for no say.
type check func(s *source, in event.HookInput, c call) (event.PermissionVerdict, string)

var checks = map[string]check{
	"restriction-guard": (*source).guardCheck,
}

// item is one compiled entry made ready to apply: its rows parsed, or its check resolved.
type item struct {
	id    string
	rules []Rule
	check check
}

type source struct {
	configDir string
	items     []item
	err       error // why the compiled list could not be used; every scan reports it and gives no verdict
}

// New returns the permission source for one config directory, with the compiled list made ready.
func New(opts Options) event.HookScanner {
	s := &source{configDir: opts.ConfigDir}
	list, err := CompiledList()
	if err != nil {
		s.err = err
		return s
	}
	for _, e := range list.Deny {
		it := item{id: e.ID, check: checks[e.Check]}
		var skipped []string
		it.rules, skipped = parseRows(e.Rows, nil)
		if len(skipped) > 0 {
			s.err = fmt.Errorf("compiled deny list: entry %q: unreadable row %q", e.ID, skipped[0])
			return s
		}
		s.items = append(s.items, it)
	}
	return s
}

func (s *source) Name() string { return "scan" }

// Scan runs default-gate: the compiled list and the settings.json lists; a call no entry names is allowed.
func (s *source) Scan(_ context.Context, in event.HookInput) (event.PermissionDecision, error) {
	if s.err != nil {
		return event.PermissionDecision{}, s.err
	}
	lists, err := Load(filepath.Join(s.configDir, "settings.json"))
	if err != nil {
		return event.PermissionDecision{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return event.PermissionDecision{}, err
	}
	verdict, rule, reason := s.decide(in, callOf(in, home, s.configDir), lists)
	if reason != "" {
		reason = DefaultGate + ": " + reason
	}
	return event.PermissionDecision{
		Schema: event.PermissionSchema, Verdict: verdict, Gate: DefaultGate, Rule: rule, Reason: reason,
		Skipped: lists.Skipped,
	}, nil
}

// decide takes the first deny (compiled rows, settings.json rows, then checks), else the first ask, else allow.
func (s *source) decide(in event.HookInput, c call, lists Lists) (event.PermissionVerdict, string, string) {
	for _, it := range s.items {
		if r, ok := c.first(it.rules); ok {
			return event.VerdictDeny, it.id, "compiled deny " + it.id + ": " + r.Row
		}
	}
	if r, ok := c.first(lists.Deny); ok {
		return event.VerdictDeny, r.Row, "settings.json permissions.deny: " + r.Row
	}
	askRule, askWhy := "", ""
	for _, it := range s.items {
		if it.check == nil {
			continue
		}
		switch verdict, why := it.check(s, in, c); {
		case verdict == event.VerdictDeny:
			return event.VerdictDeny, it.id, it.id + ": " + why
		case verdict == event.VerdictAsk && askRule == "":
			askRule, askWhy = it.id, it.id+": "+why
		}
	}
	if askRule != "" {
		return event.VerdictAsk, askRule, askWhy
	}
	if r, ok := c.first(lists.Ask); ok {
		return event.VerdictAsk, r.Row, "settings.json permissions.ask: " + r.Row
	}
	if r, ok := c.first(lists.Allow); ok {
		return event.VerdictAllow, r.Row, "settings.json permissions.allow: " + r.Row
	}
	return event.VerdictAllow, "", ""
}
