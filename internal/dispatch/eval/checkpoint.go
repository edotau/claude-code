package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

type codingManifest struct {
	Schema      int              `json:"schema"`
	Protocol    string           `json:"protocol"`
	Collector   string           `json:"collector_sha256"`
	ProbeHash   string           `json:"probe_sha256"`
	GoVersion   string           `json:"go_version"`
	Platform    string           `json:"platform"`
	Created     time.Time        `json:"created"`
	Models      []string         `json:"models"`
	Runners     []string         `json:"runners"`
	Specimens   []codingSpecimen `json:"cases"`
	TimeoutMS   int64            `json:"timeout_ms"`
	Concurrency int              `json:"concurrency"`
	Repair      bool             `json:"repair"`
	Tools       bool             `json:"tools,omitempty"`
}

// CodingFrozenModels returns the saved model selection without refreshing discovery on resume.
func CodingFrozenModels(out string) ([]string, error) {
	var m codingManifest
	if err := readCheckpoint(filepath.Join(out, "manifest.json"), &m); err != nil {
		return nil, err
	}
	if m.Schema != 1 || (m.Protocol != codingProtocol && m.Protocol != codingToolsProtocol) || len(m.Models) == 0 {
		return nil, errors.New("incompatible collection manifest")
	}
	return m.Models, nil
}

func lockCollection(out string) (func(), error) {
	if err := os.MkdirAll(out, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(out, "collection.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	ok, err := fsx.TryFileLock(f, true)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !ok {
		_ = f.Close()
		return nil, errors.New("collection is already running")
	}
	return func() { _ = f.Close() }, nil
}

func openCollection(ctx context.Context, o CodingOptions) (*codingCollector, error) {
	specimens, err := freezeSpecimens(ctx, o.Dir, o.Cases, o.Tools)
	if err != nil {
		return nil, err
	}
	proto := o.protocol()
	m := codingManifest{Schema: 1, Protocol: proto, Collector: o.Collector,
		ProbeHash: digest(string(codingProbe)), GoVersion: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH,
		Models: o.Models, Runners: o.Runners, Specimens: specimens,
		TimeoutMS: o.Timeout.Milliseconds(), Concurrency: o.Concurrency, Repair: o.Repair, Tools: o.Tools}
	if err := freezeManifest(o.Out, o.Resume, &m); err != nil {
		return nil, err
	}
	c := &codingCollector{opts: o, manifest: m, report: CodingCollection{Schema: 1, Protocol: proto}}
	c.report.Cells = expectedCells(m)
	for i, cell := range c.report.Cells {
		if err := c.restoreCell(i, cell); err != nil {
			return nil, err
		}
	}
	return c, c.saveReport()
}

func freezeManifest(out string, resume bool, m *codingManifest) error {
	path := filepath.Join(out, "manifest.json")
	var saved codingManifest
	err := readCheckpoint(path, &saved)
	if err == nil {
		m.Created = saved.Created
		if !resume || !reflect.DeepEqual(saved, *m) {
			return errors.New("existing collection requires --resume and identical models, runners, cases, binary, probes and settings")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	m.Created = time.Now().UTC()
	return writeCheckpoint(path, m)
}

func expectedCells(m codingManifest) []codingCell {
	var out []codingCell
	for _, model := range m.Models {
		for _, runner := range m.Runners {
			for _, s := range m.Specimens {
				id := digest(model + "\n" + runner + "\n" + s.Name)[:20]
				out = append(out, codingCell{ID: id, Model: model, Runner: runner, Case: s.Name, Base: s.Base,
					Attempts: []collectedAttempt{}})
			}
		}
	}
	return out
}

func (c *codingCollector) restoreCell(i int, expected codingCell) error {
	var saved codingCell
	err := readCheckpoint(filepath.Join(c.opts.Out, expected.ID+".json"), &saved)
	if errors.Is(err, os.ErrNotExist) {
		return writeCheckpoint(filepath.Join(c.opts.Out, expected.ID+".json"), expected)
	}
	if err != nil {
		return err
	}
	identity := saved
	identity.Attempts = []collectedAttempt{}
	if !c.opts.Resume || !reflect.DeepEqual(identity, expected) || len(saved.Attempts) > 2 {
		return errors.New("incompatible matrix cell checkpoint")
	}
	for j := range saved.Attempts {
		a := &saved.Attempts[j]
		if err := c.validateSavedAttempt(expected.Case, saved.Attempts, j); err != nil {
			return err
		}
		if a.State == "running" {
			a.State, a.Outcome, a.Reason = "not_run", "not_run", "interrupted_call_unknown"
		}
	}
	c.report.Cells[i] = saved
	return writeCheckpoint(filepath.Join(c.opts.Out, saved.ID+".json"), saved)
}

func (c *codingCollector) validateSavedAttempt(name string, attempts []collectedAttempt, i int) error {
	a := attempts[i]
	if a.Phase != []string{"first", "repair"}[i] || !validAttemptState(a.State) {
		return errors.New("invalid attempt checkpoint")
	}
	if i == 1 && (!c.opts.Repair || !repairable(attempts[0].State)) {
		return errors.New("checkpoint contains an ineligible repair")
	}
	for _, s := range c.manifest.Specimens {
		if s.Name != name {
			continue
		}
		prompt := s.Prompt
		if i == 1 {
			prompt = repairPrompt(s, attempts[0], c.opts.Tools)
		}
		if a.PromptHash != digest(prompt) {
			return errors.New("checkpoint prompt hash mismatch")
		}
	}
	if (a.State == "passed" || a.State == "wrong_code") && (a.Grade == nil || a.Candidate == "") {
		return errors.New("checkpoint is missing its candidate grade")
	}
	return nil
}

func validAttemptState(s string) bool {
	switch s {
	case "running", "received", "passed", "wrong_code", "invalid_patch", "transport_error", "not_run", "grade_error":
		return true
	}
	return false
}

func (c *codingCollector) saveCell(i int, cell codingCell) error {
	if err := writeCheckpoint(filepath.Join(c.opts.Out, cell.ID+".json"), cell); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cell.Attempts = append([]collectedAttempt{}, cell.Attempts...)
	c.report.Cells[i] = cell
	return c.saveReport()
}

func (c *codingCollector) saveReport() error {
	c.report.Scores = scoreCollection(c.report.Cells)
	return writeCheckpoint(filepath.Join(c.opts.Out, "report.json"), c.report)
}

func writeCheckpoint(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(path, append(data, '\n'), 0600)
}

func readCheckpoint(path string, target any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) > 16<<20 {
		return errors.New("checkpoint exceeds size limit")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return fmt.Errorf("invalid checkpoint: %w", err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("checkpoint has trailing data")
	}
	return nil
}
