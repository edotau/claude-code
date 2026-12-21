package eval

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

const (
	codingProtocol      = "coding-live-v1"
	codingToolsProtocol = "coding-tools-v1"
)

// CodingOptions freezes one live collection; Run executes exactly one requested model/runner call.
type CodingOptions struct {
	Dir, Out, Collector    string
	Models, Runners, Cases []string
	Concurrency            int
	Timeout                time.Duration
	Repair, Resume, Tools  bool
	Run                    CodingDispatch
}

func (o CodingOptions) protocol() string {
	if o.Tools {
		return codingToolsProtocol
	}
	return codingProtocol
}

// CodingRequest carries identical source context without access to the source repository or its history.
type CodingRequest struct {
	Model, Runner, Prompt, Workdir string
	Tools                          bool
}

// CodingDispatch performs one tools-disabled dispatch with no model substitution or automatic answer repairs.
type CodingDispatch func(context.Context, CodingRequest) CodingResponse

// CodingProvenance contains only safe dispatch identity fields, never endpoints, environment or credentials.
type CodingProvenance struct {
	Tries         int    `json:"tries"`
	ReportedModel string `json:"reported_model,omitempty"`
	Dispatch      string `json:"dispatch,omitempty"`
	Provider      string `json:"provider,omitempty"`
	Profile       string `json:"profile,omitempty"`
	Model         string `json:"model,omitempty"`
	Served        string `json:"served,omitempty"`
	Runner        string `json:"runner,omitempty"`
	Agent         string `json:"agent,omitempty"`
	Wire          string `json:"wire,omitempty"`
	Surface       string `json:"surface,omitempty"`
	Effort        string `json:"effort,omitempty"`
	DriverVersion string `json:"driver_version,omitempty"`
	Status        string `json:"status,omitempty"`
	ErrorKind     string `json:"error_kind,omitempty"`
	ToolsObserved bool   `json:"tools_observed"`
}

// CodingResponse is a bounded, sanitized driver result; Outcome is empty on success, otherwise a failure category.
type CodingResponse struct {
	Text       string           `json:"text,omitempty"`
	Partial    string           `json:"partial,omitempty"`
	Outcome    string           `json:"outcome,omitempty"`
	Reason     string           `json:"reason,omitempty"`
	Usage      *meter.Usage     `json:"usage"`
	Provenance CodingProvenance `json:"provenance"`
}

type collectedAttempt struct {
	Phase      string    `json:"phase"`
	State      string    `json:"state"`
	PromptHash string    `json:"prompt_sha256"`
	Started    time.Time `json:"started,omitzero"`
	ElapsedMS  int64     `json:"elapsed_ms"`
	CodingResponse
	Patch     string       `json:"patch,omitempty"`
	Candidate string       `json:"candidate_sha,omitempty"`
	Grade     *codingGrade `json:"grade,omitempty"`
	Detail    string       `json:"detail,omitempty"`
}

type codingCell struct {
	ID       string             `json:"id"`
	Model    string             `json:"model"`
	Runner   string             `json:"runner"`
	Case     string             `json:"case"`
	Base     string             `json:"base"`
	Attempts []collectedAttempt `json:"attempts"`
}

// CodingCollection retains every expected matrix cell, including calls that never produced a candidate.
type CodingCollection struct {
	Schema   int              `json:"schema"`
	Protocol string           `json:"protocol"`
	Controls []codingGrade    `json:"controls"`
	Cells    []codingCell     `json:"cells"`
	Scores   []collectedScore `json:"scores"`
}

type codingCollector struct {
	opts     CodingOptions
	manifest codingManifest
	report   CodingCollection
	mu       sync.Mutex
}

// CollectCoding validates controls, collects a bounded matrix and checkpoints every attempt before grading.
func CollectCoding(ctx context.Context, opts CodingOptions) (CodingCollection, error) {
	if err := validateCollection(opts); err != nil {
		return CodingCollection{}, err
	}
	unlock, err := lockCollection(opts.Out)
	if err != nil {
		return CodingCollection{}, err
	}
	defer unlock()
	c, err := openCollection(ctx, opts)
	if err != nil {
		return CodingCollection{}, err
	}
	c.report.Controls, err = codingControls(ctx, opts.Dir, grade)
	if err != nil {
		return c.report, errors.New("historical controls failed; collection was not started")
	}
	if err := c.saveReport(); err != nil {
		return c.report, err
	}
	indices := make([]int, len(c.report.Cells))
	for i := range indices {
		indices[i] = i
	}
	err = parallel.ForEach(ctx, opts.Concurrency, indices, c.collectCell)
	c.report.Scores = scoreCollection(c.report.Cells)
	return c.report, errors.Join(err, c.saveReport())
}

func validateCollection(o CodingOptions) error {
	if o.Out == "" || o.Dir == "" || o.Collector == "" || o.Run == nil {
		return errors.New("collection requires workdir, out, collector identity and dispatch function")
	}
	if o.Concurrency < 1 || o.Concurrency > 2 || o.Timeout <= 0 {
		return errors.New("concurrency must be 1 or 2 and timeout must be positive")
	}
	for _, list := range [][]string{o.Models, o.Runners, o.Cases} {
		if len(list) == 0 {
			return errors.New("models, runners and cases must be nonempty")
		}
		seen := map[string]bool{}
		for _, v := range list {
			if !safeIdentifier(v) || seen[v] {
				return errors.New("lists require unique plain identifiers")
			}
			seen[v] = true
		}
	}
	for _, r := range o.Runners {
		if r != "pi" && r != "serve" {
			return errors.New("runners must be pi or serve")
		}
	}
	for _, name := range o.Cases {
		if !slices.Contains([]string{"script", "cursor", "index"}, name) {
			return errors.New("cases must be script, cursor or index")
		}
	}
	return nil
}

func safeIdentifier(v string) bool {
	return v != "" && len(v) < 160 && strings.IndexFunc(v, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_' && r != '.'
	}) == -1
}

// Render reports measured denominators separately from transport and ungraded outcomes.
func (r CodingCollection) Render(w io.Writer) {
	for _, s := range r.Scores {
		tokens := "unknown"
		if s.Tokens != nil {
			tokens = fmt.Sprint(*s.Tokens)
		}
		fmt.Fprintf(w, "%s %s first=%d/%d repaired=%d/%d solved=%d/%d expected=%d transport=%d ungraded=%d %dms tokens=%s\n",
			s.Model, s.Runner, s.FirstPass, s.FirstGraded, s.Repaired, s.RepairGraded, s.Solved, s.Gradable, s.Expected,
			s.Transport, s.Ungraded, s.ElapsedMS, tokens)
	}
}
