// Package templates renders docs/templates/*.md from the Go values the harness uses at run time.
package templates

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/hooks/remember"
	"github.com/edotau/claude-code/internal/hooks/spawn"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// File is one generated template: its name under docs/templates, the Go symbol it comes from and who uses it.
type File struct {
	Name, Source, UsedBy, Body string
}

// Drift is one template whose file on disk is missing or differs from what Render returns.
type Drift struct {
	Name, Reason string
}

// Render builds every generated template; a placeholder names its field and a render error shows in the file.
func Render() []File {
	var handback bytes.Buffer
	if err := json.Indent(&handback, []byte(spawn.HandbackShape()), "", "  "); err != nil {
		handback.Reset()
		handback.WriteString(spawn.HandbackShape())
	}
	brief := subagents.Brief{
		Schema: subagents.BriefSchema, Role: subagents.RoleAuthor, Goal: "<one outcome, and why it is wanted>",
		Owns:     []string{"<exact file or directory the leaf may edit; a scout brief says read-only, a reviewer brief lists the files it fixes>"},
		Context:  []string{"<[file:symbol] entry point, decision, recalled note or plan path; name files, never paste them>"},
		RuledOut: []string{"<approach tried or rejected, or a fact already checked>"},
		Recall: []subagents.RecallRef{
			{Kind: subagents.RecallNote, Name: "<note name>", Path: "<memory/ path of the note>", Why: "<why it bears here>"},
			{Kind: subagents.RecallGuidance, Name: "<guidance section id>", Path: "<file holding the section>"},
		},
		DoneCheck: "<command whose output proves the goal, and what correct output looks like>",
		OnBlock:   "<what to report on a missing credential, a red check, an unowned file or a missing dependency>",
	}
	briefText, err := brief.Render()
	if err != nil {
		briefText = err.Error()
	}
	report := memo.Report{
		Question: "<what was asked, and why>", Method: "<how it was checked: commands, sources, sample size>",
		Findings: "<what was found, one bullet per finding>",
		Evidence: "<file:line, command output or record id behind each finding>",
		Verdict:  "<the answer in one or two lines, and what stays open>",
	}
	front := memo.Frontmatter{Name: "<name>", Description: "<description>", Type: memo.NoteProject}
	reportFront := front
	reportFront.Type = memo.NoteReport
	files := []File{
		example("handback.md", "spawn.HandbackShape", "Hand-back", "json",
			"Written by subagents; read by SubagentStop and the parent agent.", handback.String()),
		example("handoff.md", "remember.HandoffExample", "Handoff", "markdown",
			"Written by PreCompact or by hand; the next session of the `agent` CLI in this repo loads it once.",
			remember.HandoffExample()),
		example("note.md", "bank.NoteExample", "Note", "markdown",
			"Written by bank.Apply; read by memory recall and agents.", bank.NoteExample(front)),
		example("brief.md", "subagents.Brief.Render", "Brief", "text",
			"Written by agents dispatch; read by the leaf agent and SubagentStart.", briefText),
		example("report.md", "memo.Report.Render + bank.RenderNote", "Report", "markdown",
			"Written by agents as report notes; read by memory recall and subsequent agents.",
			bank.RenderNote(memo.Note{Frontmatter: reportFront, Body: report.Render()})),
	}
	return append(files, readme(files))
}

// Relays renders the forwarding wrappers under agents/ from one prompt, so every vendor relay behaves the same.
func Relays() []File {
	relays := vendorcfg.Relays()
	out := make([]File, 0, len(relays))
	for _, r := range relays {
		out = append(out, File{Name: r.Name + ".md", Source: "vendorcfg.Relays", UsedBy: "Agent hosts", Body: r.File()})
	}
	return out
}

// example wraps one rendered shape in the generated-file layout: one H1, who uses it, one code fence.
func example(name, source, title, language, usedBy, body string) File {
	return File{Name: name, Source: source, UsedBy: usedBy, Body: "# " + title + " template\n\n" +
		usedBy + "\n\n```" + language + "\n" + strings.TrimRight(body, "\n") + "\n```\n"}
}

func readme(files []File) File {
	const source = "templates.Render"
	var b strings.Builder
	b.WriteString("# Templates\n\n")
	b.WriteString("| File | Go source symbol | Used by |\n| --- | --- | --- |\n")
	for _, f := range files {
		fmt.Fprintf(&b, "| [%s](%s) | `%s` | %s |\n", f.Name, f.Name, f.Source, f.UsedBy)
	}
	b.WriteString("| [plan.md](plan.md) | Hand-written | Planning agents |\n")
	return File{Name: "README.md", Source: source, UsedBy: "Template readers", Body: b.String()}
}

// Write brings dir in line with files and returns the names whose bytes changed.
func Write(dir string, files []File) ([]string, error) {
	changed := []string{}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return changed, err
	}
	for _, f := range files {
		path := filepath.Join(dir, f.Name)
		have, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return changed, err
		}
		if bytes.Equal(have, []byte(f.Body)) {
			continue
		}
		if err := fsx.WriteAtomic(path, []byte(f.Body), 0o644); err != nil {
			return changed, err
		}
		changed = append(changed, f.Name)
	}
	return changed, nil
}

// Check lists the files that are missing from dir or differ there; it never writes.
func Check(dir string, files []File) []Drift {
	drift := []Drift{}
	for _, f := range files {
		have, err := os.ReadFile(filepath.Join(dir, f.Name))
		switch {
		case os.IsNotExist(err):
			drift = append(drift, Drift{Name: f.Name, Reason: "missing file"})
		case err != nil:
			drift = append(drift, Drift{Name: f.Name, Reason: err.Error()})
		case !bytes.Equal(have, []byte(f.Body)):
			drift = append(drift, Drift{Name: f.Name, Reason: "content differs"})
		}
	}
	return drift
}
