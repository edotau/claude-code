package exec

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// prefacePartialBytes bounds the prior's partial output carried in the preface; the tail is where it stopped.
const prefacePartialBytes = 4000

// TakeoverNote says why a takeover was unusual; empty means the prior was cut off by a stall, idle or deadline limit.
type TakeoverNote string

// Takeover notes; each reports, none refuses.
const (
	TakeoverPriorRunning TakeoverNote = "prior_running" // the prior record still says running
	TakeoverPriorOK      TakeoverNote = "prior_ok"      // the prior ended ok
	TakeoverNoCutoff     TakeoverNote = "no_cutoff"     // the prior failed or was canceled without hitting a limit
)

// Takeover runs a successor that inherits prior's workdir, lane and session, prefaced by where prior stopped.
func (s *Supervisor) Takeover(ctx context.Context, prior ids.DispatchID, spec subagents.LaunchSpec, hops []route.Resolved) (Result, error) {
	data, err := os.ReadFile(s.RecordPath(prior))
	if err != nil {
		return Result{}, fmt.Errorf("exec: takeover: read prior record: %w", err)
	}
	var prev subagents.Dispatch
	if err := json.Unmarshal(data, &prev); err != nil {
		return Result{}, fmt.Errorf("exec: takeover: parse prior record %s: %w", prior, err)
	}
	spec.Trace.TakeoverOf = prior
	if spec.Workdir == "" {
		spec.Workdir = prev.CWD
	}
	if spec.Trace.Lane == "" {
		spec.Trace.Lane = prev.Trace.Lane
	}
	if spec.SessionID == "" && resumable(prev, hops) {
		spec.SessionID = prev.SessionID
	}
	spec.Prompt = preface(prev) + spec.Prompt
	res, err := s.Run(ctx, spec, hops)
	res.Unusual = noteFor(prev)
	return res, err
}

// resumable holds when every hop is the prior's agent and runner, so no hop gets a session id it cannot open.
func resumable(prev subagents.Dispatch, hops []route.Resolved) bool {
	if prev.SessionID == "" {
		return false
	}
	for _, h := range hops {
		if h.Agent != prev.Route.Agent || h.Runner != prev.Route.Runner {
			return false
		}
	}
	return true
}

func noteFor(prev subagents.Dispatch) TakeoverNote {
	switch {
	case prev.Status == status.DispatchRunning:
		return TakeoverPriorRunning
	case prev.Status == status.DispatchOK:
		return TakeoverPriorOK
	case prev.Limit == nil:
		return TakeoverNoCutoff
	}
	return ""
}

// preface states where the prior stopped, ahead of the successor's own prompt.
func preface(prev subagents.Dispatch) string {
	var b strings.Builder
	// The first line is the record description the dispatch band shows, so it leads with the task taken over.
	fmt.Fprintf(&b, "Takeover: %s (dispatch %s stopped with status %s", cmp.Or(prev.Description, "task"), prev.ID, prev.Status)
	if prev.ErrorKind != "" {
		fmt.Fprintf(&b, "; %s: %s", prev.ErrorKind, prev.Error)
	}
	b.WriteString(").\n")
	if l := prev.Limit; l != nil {
		fmt.Fprintf(&b, "Limit hit: %s, %d %s allowed, %d observed.\n", l.Budget, l.Limit, l.Unit, l.Observed)
	}
	changed := "none"
	if len(prev.Changed) > 0 {
		changed = strings.Join(prev.Changed, ", ")
	}
	fmt.Fprintf(&b, "Files it changed in the workdir: %s.\n", changed)
	if p := tail(prev.PartialOutput, prefacePartialBytes); p != "" {
		fmt.Fprintf(&b, "The end of its partial output:\n<<<\n%s\n>>>\n", p)
	}
	b.WriteString("Continue its task from there.\n\n")
	return b.String()
}

// tail keeps the last n bytes of s, starting on a rune boundary.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return "..." + s[i:]
}
