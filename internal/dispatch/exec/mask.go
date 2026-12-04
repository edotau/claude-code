package exec

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/redact"
)

// minMaskLen keeps short flag-like values such as "1", "true" or a user name from masking ordinary words.
const minMaskLen = 8

// WithScrubber returns a copy whose dispatches also mask what sc masks, on top of the launch environment's values.
func (s *Supervisor) WithScrubber(sc *redact.Scrubber) *Supervisor {
	c := *s
	c.scrub = sc
	return &c
}

// scrubberFor adds the maskable launch values to extra; nil means nothing to mask, so the hot path skips scrubbing.
func scrubberFor(env []string, extra *redact.Scrubber) *redact.Scrubber {
	var vals []string
	for _, kv := range env {
		name, v, ok := strings.Cut(kv, "=")
		if !ok || !maskable(name, v) {
			continue
		}
		vals = append(vals, v)
		// Raw carries vendor JSON, where a value with quotes, backslashes or <>& appears in its escaped form.
		if q, err := json.Marshal(v); err == nil && string(q[1:len(q)-1]) != v {
			vals = append(vals, string(q[1:len(q)-1]))
		}
	}
	if len(vals) == 0 {
		return extra
	}
	return extra.WithValues(vals)
}

// maskable skips short values, locale settings, and absolute paths or path lists such as PATH, HOME and TMPDIR.
func maskable(name, v string) bool {
	if len(v) < minMaskLen || name == "LANG" || name == "LANGUAGE" || strings.HasPrefix(name, "LC_") {
		return false
	}
	for _, p := range filepath.SplitList(v) {
		if !filepath.IsAbs(p) {
			return true
		}
	}
	return false
}

// maskMsg masks one event; a secret split across two events is not caught here, since joining them would delay events.
func (r *dispatchRun) maskMsg(m subagents.StreamMsg) subagents.StreamMsg {
	m.Text, m.ToolName = r.maskText(m.Text), r.maskText(m.ToolName)
	if len(m.Raw) == 0 {
		return m
	}
	in := string(m.Raw)
	out := r.scrub.String(in)
	switch {
	case out == in:
	case json.Valid([]byte(out)):
		m.Raw = []byte(out)
	default:
		m.Raw = nil // a mask that spanned JSON syntax leaves the typed fields as the only record of this event
	}
	return m
}

// maskText masks a record or completion field; it is the identity when the dispatch has nothing to mask.
func (r *dispatchRun) maskText(s string) string {
	if r.scrub == nil || s == "" {
		return s
	}
	return r.scrub.String(s)
}

// maskTries returns tries with each hop error masked, leaving the caller's slice unchanged.
func (r *dispatchRun) maskTries(tries []HopTry) []HopTry {
	if r.scrub == nil {
		return tries
	}
	out := make([]HopTry, len(tries))
	for i, t := range tries {
		t.Error = r.maskText(t.Error)
		out[i] = t
	}
	return out
}
