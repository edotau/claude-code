// Command rulegen compiles the shell rule files (YAML) into the Go table the PATH shim links, so it decodes no YAML.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/edotau/claude-code/internal/tools/shellwrap"
	"go.yaml.in/yaml/v4"
)

const (
	ruleSchema = 1
	anyTool    = "any"
	reasonMax  = 120
)

var (
	toolPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9+._-]*$`)
	slugPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// fileDoc is one rule file as authored.
type fileDoc struct {
	Schema         int       `yaml:"schema"`
	Tool           string    `yaml:"tool"`
	LongSingleDash bool      `yaml:"long_single_dash"`
	Rules          []ruleDoc `yaml:"rules"`
}

// ruleDoc adds the human-only fields that the compiled table drops.
type ruleDoc struct {
	shellwrap.Rule `yaml:",inline"`
	Description    string `yaml:"description"`
}

// table is one tool's compiled rules.
type table struct {
	keep, wrap []shellwrap.Rule
	long       bool
}

func main() {
	in := flag.String("in", "ruledata", "directory of <tool>.yaml rule files")
	out := flag.String("out", "table_gen.go", "generated Go file")
	flag.Parse()
	if err := run(*in, *out); err != nil {
		fmt.Fprintln(os.Stderr, "rulegen:", err)
		os.Exit(1)
	}
}

func run(in, out string) error {
	docs, err := loadAll(in)
	if err != nil {
		return err
	}
	tables, err := compile(docs)
	if err != nil {
		return err
	}
	src, err := format.Source(render(tables))
	if err != nil {
		return fmt.Errorf("format generated source: %w", err)
	}
	return os.WriteFile(out, src, 0o644)
}

// loadAll decodes every rule file, the any file first so its keep rules run before each tool's own.
func loadAll(dir string) ([]fileDoc, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, fmt.Errorf("list rule files: %w", err)
	}
	sort.SliceStable(paths, func(i, j int) bool { return stem(paths[i]) == anyTool && stem(paths[j]) != anyTool })
	var docs []fileDoc
	var errs []error
	ids := map[shellwrap.RuleID]string{}
	for _, p := range paths {
		doc, err := load(p)
		if err == nil {
			err = validate(doc, stem(p), ids)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p, err))
			continue
		}
		docs = append(docs, doc)
	}
	return docs, errors.Join(errs...)
}

func stem(p string) string { return strings.TrimSuffix(filepath.Base(p), ".yaml") }

func load(path string) (fileDoc, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fileDoc{}, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var doc fileDoc
	if err := dec.Decode(&doc); err != nil {
		return fileDoc{}, fmt.Errorf("decode: %w", err)
	}
	return doc, nil
}

// validate checks one file against the shell-rules v1 shape; ids records every id seen to catch duplicates.
func validate(doc fileDoc, fileStem string, ids map[shellwrap.RuleID]string) error {
	var errs []error
	if doc.Schema != ruleSchema {
		errs = append(errs, fmt.Errorf("schema %d, want %d", doc.Schema, ruleSchema))
	}
	if doc.Tool != fileStem || !toolPattern.MatchString(doc.Tool) {
		errs = append(errs, fmt.Errorf("tool %q must be a command head equal to the file stem %q", doc.Tool, fileStem))
	}
	if doc.Tool == anyTool && doc.LongSingleDash {
		errs = append(errs, errors.New("long_single_dash belongs to a tool file, not the any file"))
	}
	for _, r := range doc.Rules {
		if err := validateRule(r, doc.Tool); err != nil {
			errs = append(errs, fmt.Errorf("rule %q: %w", r.ID, err))
		}
		if prev, dup := ids[r.ID]; dup {
			errs = append(errs, fmt.Errorf("rule %q also defined in %s", r.ID, prev))
		}
		ids[r.ID] = fileStem
	}
	return errors.Join(errs...)
}

func validateRule(r ruleDoc, tool string) error {
	var errs []error
	slug, ok := strings.CutPrefix(string(r.ID), tool+".")
	if !ok || !slugPattern.MatchString(slug) {
		errs = append(errs, fmt.Errorf("id must be %s.<slug>", tool))
	}
	if strings.TrimSpace(r.Description) == "" {
		errs = append(errs, errors.New("description is required"))
	}
	if len(r.Reason) > reasonMax {
		errs = append(errs, fmt.Errorf("reason is %d chars, at most %d", len(r.Reason), reasonMax))
	}
	return errors.Join(append(errs, validateAction(r, tool))...)
}

func validateAction(r ruleDoc, tool string) error {
	var errs []error
	switch r.Action {
	case shellwrap.ActionKeep:
		if r.Reason == "" || r.Pipe != "" {
			errs = append(errs, errors.New("a keep rule needs a reason and takes no pipe"))
		}
	case shellwrap.ActionWrap:
		if !slices.Contains([]shellwrap.PipeSafety{"", shellwrap.PipeNone, shellwrap.PipeProducer, shellwrap.PipeBoth}, r.Pipe) {
			errs = append(errs, fmt.Errorf("pipe %q is not none, producer or both", r.Pipe))
		}
		if tool == anyTool && len(r.Match.Command) == 0 {
			errs = append(errs, errors.New("a wrap rule in the any file must list its tools in match.command"))
		}
	default:
		errs = append(errs, fmt.Errorf("action %q is not keep or wrap", r.Action))
	}
	return errors.Join(errs...)
}

// compile spreads each rule onto the tables of the tools it targets, keeping file order.
func compile(docs []fileDoc) (map[string]*table, error) {
	tables := map[string]*table{}
	for _, d := range docs {
		if d.Tool != anyTool {
			tables[d.Tool] = &table{long: d.LongSingleDash}
		}
		for _, r := range d.Rules {
			for _, c := range r.Match.Command {
				if !toolPattern.MatchString(string(c)) {
					return nil, fmt.Errorf("rule %q: command %q is not a command head", r.ID, c)
				}
				if tables[string(c)] == nil {
					tables[string(c)] = &table{}
				}
			}
		}
	}
	for _, d := range docs {
		for _, r := range d.Rules {
			for _, name := range targets(r, d.Tool, tables) {
				add(tables[name], r.Rule)
			}
		}
	}
	return tables, nil
}

// targets lists the tools a rule applies to: its command list, else its file's tool, else (any file) every tool.
func targets(r ruleDoc, tool string, tables map[string]*table) []string {
	if len(r.Match.Command) > 0 {
		out := make([]string, len(r.Match.Command))
		for i, c := range r.Match.Command {
			out[i] = string(c)
		}
		return out
	}
	if tool != anyTool {
		return []string{tool}
	}
	return sortedKeys(tables)
}

// add files a rule under keep or wrap, dropping its command match since the table key already resolves it.
func add(t *table, r shellwrap.Rule) {
	r.Match.Command = nil
	if r.Action == shellwrap.ActionKeep {
		t.keep = append(t.keep, r)
		return
	}
	if r.Pipe == "" {
		r.Pipe = shellwrap.PipeNone
	}
	t.wrap = append(t.wrap, r)
}

func sortedKeys(tables map[string]*table) []string {
	keys := make([]string, 0, len(tables))
	for k := range tables {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
