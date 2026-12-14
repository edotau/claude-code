package bank

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// Apply runs upsert, append, delete and reindex ops under the bank lock, then reindexes and regenerates MEMORY.md.
func (s *Store) Apply(ctx context.Context, b memo.Batch, maxIndexRows int) (memo.Batch, error) {
	b.Status = status.JobFailed
	if err := s.requireWritable(); err != nil {
		return b, err
	}
	release, err := lockBank(ctx, s.lockPath)
	if err != nil {
		return b, err
	}
	defer release()
	var fullReindex bool
	var touched []string
	for _, op := range b.Ops {
		rel, err := s.applyOp(op)
		if err != nil {
			return b, err
		}
		if op.Kind == memo.OpReindex {
			fullReindex = true
		} else if rel != "" {
			touched = append(touched, rel)
		}
	}
	var stats ReindexStats
	if fullReindex {
		stats, err = s.reindexHeld(ctx)
	} else {
		stats, err = s.syncPathsHeld(ctx, touched)
	}
	if err != nil {
		return b, err
	}
	changed := stats.Changed + stats.Moved + stats.Removed
	needIndex := fullReindex || changed > 0
	if !needIndex {
		_, statErr := os.Stat(filepath.Join(s.dir, IndexFile))
		needIndex = statErr != nil
	}
	if needIndex {
		if _, err := s.writeIndexHeld(ctx, maxIndexRows); err != nil {
			return b, err
		}
	}
	b.Status, b.Outcome = status.JobPassed, status.OutcomeUnchanged
	if changed > 0 {
		b.Outcome = status.OutcomeChanged
	}
	return b, nil
}

// applyOp performs one file change inside the notes directory and returns the touched relative path.
func (s *Store) applyOp(op memo.Op) (string, error) {
	rel := op.Path
	if rel == "" && op.Note != nil {
		rel = op.Note.Path
	}
	if rel == "" && op.Entry != nil {
		rel = op.Entry.Path
	}
	if op.Kind == memo.OpReindex {
		return "", nil
	}
	target := filepath.Join(s.dir, filepath.FromSlash(rel))
	if in, err := fsx.Within(s.dir, target); rel == "" || err != nil || !in || !strings.HasSuffix(rel, ".md") {
		return "", fmt.Errorf("bank: %s %q: the path must be a .md file inside the notes directory", op.Kind, rel)
	}
	switch {
	case op.Kind == memo.OpUpsert && op.Note != nil:
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return "", fmt.Errorf("bank: %w", err)
		}
		return filepath.ToSlash(rel), fsx.WriteAtomic(target, []byte(RenderNote(*op.Note)), 0o644)
	case op.Kind == memo.OpAppend && op.Entry != nil:
		return filepath.ToSlash(rel), appendEntry(target, *op.Entry)
	case op.Kind == memo.OpDelete:
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("bank: delete %s: %w", rel, err)
		}
		return filepath.ToSlash(rel), nil
	}
	return "", fmt.Errorf("bank: %s on %q is not something Apply runs", op.Kind, rel)
}

// appendEntry adds an entry to the end of a bank file: a titled entry as a section, an untitled one as a bullet.
func appendEntry(target string, e memo.Entry) error {
	have, err := os.ReadFile(target)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("bank: read %s: %w", target, err)
	}
	text := strings.TrimRight(string(have), "\n")
	if text != "" {
		text += "\n"
	}
	if e.Title != "" {
		text += "\n## " + e.Title + "\n\n" + strings.TrimSpace(e.Body) + "\n"
	} else {
		text += "- " + strings.TrimSpace(e.Body) + "\n"
	}
	return fsx.WriteAtomic(target, []byte(text), 0o644)
}

// NoteExample renders placeholder content with RenderNote, so the template is the layout Apply writes.
func NoteExample(f memo.Frontmatter) string {
	return RenderNote(memo.Note{
		Frontmatter: f,
		Body:        "# <title>\n\n- <one fact per bullet; link related notes as [[note-name]]>\n",
		CodeLinks:   []memo.LinkRef{{Kind: memo.LinkPkg, Target: "<dir>"}, {Kind: memo.LinkSym, Target: "<pkg>.<Name>"}},
	})
}

// RenderNote writes a note in the native layout: name and description on top, everything else under metadata.
func RenderNote(n memo.Note) string {
	f := n.Frontmatter
	meta := map[string]any{"type": string(f.Type)}
	for k, v := range f.Extra {
		meta[k] = v
		if v == "true" || v == "false" {
			meta[k] = v == "true" // the native loader reads pinned as a boolean
		}
	}
	set := func(key string, vals []string) {
		if len(vals) > 0 {
			meta[key] = vals
		}
	}
	if f.Category != "" {
		meta["category"] = string(f.Category)
	}
	if f.Repo != "" {
		meta["repo"] = f.Repo
	}
	if f.Project != "" {
		meta["project"] = f.Project
	}
	if f.Scope != "" {
		meta["scope"] = f.Scope
	}
	set("tags", f.Tags)
	set("keywords", f.Keywords)
	var about []string
	for _, l := range n.CodeLinks {
		about = append(about, l.String())
	}
	sort.Strings(about)
	set("about", about)
	head, err := yaml.Marshal(struct {
		Name        string         `yaml:"name"`
		Description string         `yaml:"description"`
		Metadata    map[string]any `yaml:"metadata"`
	}{f.Name, f.Description, meta})
	if err != nil {
		head = []byte("name: " + f.Name + "\n")
	}
	return "---\n" + string(head) + "---\n\n" + strings.TrimLeft(n.Body, "\n")
}

// InitResult reports how many canonical memory directories and starter bank files InitLayout created.
type InitResult struct {
	DirsCreated  int `json:"dirs_created"`
	FilesCreated int `json:"files_created"`
}

var coreLayoutDirs = []string{"principles", "feedback", "notes", "reports", "techdebt", "handoffs", "codegraph"}

var starterBankFiles = []struct{ name, body string }{
	{"activeContext.md", "# Active Context\n"},
	{"progress.md", "# Progress\n"},
	{"decisionLog.md", "# Decision Log\n"},
	{"conventions.md", "# Conventions\n"},
	{"sessionHistory.md", "# Session History\n"},
}

// InitLayout idempotently ensures the native memory directory tree (including local archive/) and starter files exist.
func InitLayout(dir string) (InitResult, error) {
	return InitLayoutWithArchive(dir, false)
}

// InitLayoutWithArchive ensures the native memory tree exists, omitting or pruning an empty archive/ dir when off-disk
// archiving is enabled so opted-in machines keep no unused local archive folder.
func InitLayoutWithArchive(dir string, offDiskArchive bool) (InitResult, error) {
	var res InitResult
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return res, fmt.Errorf("bank: create %s: %w", dir, err)
	}
	dirs := coreLayoutDirs
	if !offDiskArchive {
		dirs = append(append([]string(nil), coreLayoutDirs...), "archive")
	}
	for _, sub := range dirs {
		p := filepath.Join(dir, sub)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if err := os.MkdirAll(p, 0o755); err != nil {
				return res, fmt.Errorf("bank: create %s: %w", p, err)
			}
			res.DirsCreated++
		}
	}
	if offDiskArchive {
		_ = os.Remove(filepath.Join(dir, "archive")) // removes archive/ only if empty; pending files stay intact
	}
	for _, f := range starterBankFiles {
		p := filepath.Join(dir, f.name)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if err := fsx.WriteAtomic(p, []byte(f.body), 0o644); err != nil {
				return res, fmt.Errorf("bank: seed %s: %w", p, err)
			}
			res.FilesCreated++
		}
	}
	return res, nil
}
