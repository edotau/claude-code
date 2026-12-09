// Package scan gives a tool call its one verdict, from named gates; default-gate is the first and the minimum.
//
// Full deny is the owner's settings.json rows plus the list compiled into the binary (assets settings/deny.json).
package scan

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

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
	"tmp":               (*source).tmpCheck,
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
	for _, e := range slices.Concat(list.Deny, list.Allow) {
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
	out := s.decide(in, callOf(in, home, s.configDir), lists)
	if out.Reason != "" {
		out.Reason = DefaultGate + ": " + out.Reason
	}
	out.Schema, out.Gate, out.Skipped = event.PermissionSchema, DefaultGate, lists.Skipped
	return out, nil
}

func verdict(v event.PermissionVerdict, rule, reason string) event.PermissionDecision {
	return event.PermissionDecision{Verdict: v, Rule: rule, Reason: reason}
}

// decide takes the first deny (compiled rows, settings.json rows, checks), then a compiled allow, then the first ask.
func (s *source) decide(in event.HookInput, c call, lists Lists) event.PermissionDecision {
	for _, it := range s.items {
		if r, ok := c.first(it.rules); ok {
			return verdict(event.VerdictDeny, it.id, "compiled deny "+it.id+": "+r.Row)
		}
	}
	if r, ok := c.first(lists.Deny); ok {
		return verdict(event.VerdictDeny, r.Row, "settings.json permissions.deny: "+r.Row)
	}
	var allow, ask event.PermissionDecision
	for _, it := range s.items {
		if it.check == nil {
			continue
		}
		switch v, why := it.check(s, in, c); {
		case v == event.VerdictDeny:
			return verdict(v, it.id, it.id+": "+why)
		case v == event.VerdictAllow && allow.Verdict == "":
			allow = verdict(v, it.id, it.id+": "+why)
			allow.Explicit = true
		case v == event.VerdictAsk && ask.Verdict == "":
			ask = verdict(v, it.id, it.id+": "+why)
		}
	}
	switch {
	case allow.Verdict != "":
		return allow
	case ask.Verdict != "":
		return ask
	}
	if r, ok := c.first(lists.Ask); ok {
		return verdict(event.VerdictAsk, r.Row, "settings.json permissions.ask: "+r.Row)
	}
	if r, ok := c.first(lists.Allow); ok {
		return verdict(event.VerdictAllow, r.Row, "settings.json permissions.allow: "+r.Row)
	}
	return verdict(event.VerdictAllow, "", "")
}
