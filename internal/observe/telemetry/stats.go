package telemetry

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
)

// Summary groups kind/name/sub-kind/model; percentiles use nearest rank, including zero-byte observations.
type Summary struct {
	Kind     string  `json:"kind"`
	Name     string  `json:"name"`
	SubKind  string  `json:"sub_kind,omitempty"`
	Model    string  `json:"model,omitempty"`
	Count    int     `json:"count"`
	Overruns int     `json:"overruns"`
	Errors   int     `json:"errors"`
	P50MS    float64 `json:"p50_ms"`
	P95MS    float64 `json:"p95_ms"`
	P50Bytes int     `json:"p50_bytes"`
	P95Bytes int     `json:"p95_bytes"`
}

type groupKey struct {
	kind, name, subKind, model string
}

type samples struct {
	ms       []float64
	bytes    []int
	overruns int
	errors   int
}

// Summarize reports events at or after since, sorted by kind/name/sub-kind/model; a missing log yields an empty slice.
func (r *Recorder) Summarize(since time.Time) ([]Summary, error) {
	groups := make(map[groupKey]*samples)
	err := r.walk(since, func(e Event) {
		key := groupKey{e.Kind, e.Name, e.SubKind, e.Model}
		group := groups[key]
		if group == nil {
			group = &samples{}
			groups[key] = group
		}
		group.add(e)
	})
	if err != nil {
		return nil, err
	}
	out := make([]Summary, 0, len(groups))
	for key, group := range groups {
		out = append(out, group.summary(key))
	}
	slices.SortFunc(out, compareSummary)
	return out, nil
}

// errorField is the key only a failed row carries, so a fault scan decodes those lines and no others.
var errorField = []byte(`"error":`)

// HookFaults lists the hook rows that failed at or after since, oldest first; a missing log yields none.
func (r *Recorder) HookFaults(since time.Time) ([]Event, error) {
	info, err := os.Stat(r.path)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && info.ModTime().Before(since)) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat telemetry: %w", err)
	}
	raw, err := os.ReadFile(r.path)
	if err != nil {
		return nil, fmt.Errorf("read telemetry: %w", err)
	}
	var out []Event
	for {
		at := bytes.Index(raw, errorField)
		if at < 0 {
			return out, nil
		}
		start := bytes.LastIndexByte(raw[:at], '\n') + 1
		line, rest, complete := bytes.Cut(raw[start:], []byte{'\n'})
		raw = rest
		var e Event
		if complete && json.Unmarshal(line, &e) == nil && e.Kind == "hook" && e.Error != "" && !e.Timestamp.Before(since) {
			out = append(out, e)
		}
	}
}

// Hook bytes are per-module contributions; record one aggregate event to measure whole-prompt byte totals.
func (s *samples) add(e Event) {
	s.ms = append(s.ms, e.ElapsedMS)
	s.bytes = append(s.bytes, e.Bytes)
	if e.Overrun {
		s.overruns++
	}
	if e.Error != "" || e.Status == status.DispatchFailed || e.Status == status.DispatchLost {
		s.errors++
	}
}

func (s *samples) summary(key groupKey) Summary {
	slices.Sort(s.ms)
	slices.Sort(s.bytes)
	return Summary{
		Kind: key.kind, Name: key.name, SubKind: key.subKind, Model: key.model,
		Count: len(s.ms), Overruns: s.overruns, Errors: s.errors,
		P50MS: percentile(s.ms, 50), P95MS: percentile(s.ms, 95),
		P50Bytes: percentile(s.bytes, 50), P95Bytes: percentile(s.bytes, 95),
	}
}

// percentile selects ceil(n*p/100)-1 from a sorted sample; no interpolation invents unobserved byte counts.
func percentile[T int | float64](sorted []T, p int) T {
	if len(sorted) == 0 {
		return 0
	}
	n := len(sorted)
	index := (n/100)*p + ((n%100)*p+99)/100 - 1
	return sorted[index]
}

func compareSummary(a, b Summary) int {
	return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name),
		cmp.Compare(a.SubKind, b.SubKind), cmp.Compare(a.Model, b.Model))
}
