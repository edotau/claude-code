package pack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dev/transcript"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Spec is what to inline around a task: tracked files under Dirs and Files globs, plus the HEAD diff when Diff is set.
type Spec struct {
	Dirs         []string `json:"dirs,omitempty"`
	Files        []string `json:"files,omitempty"`
	Diff         bool     `json:"diff,omitempty"`
	Index        bool     `json:"index,omitempty"`     // prepend a nested index of every matched path
	MaxFiles     int      `json:"max_files,omitempty"` // 0 = DefaultMaxFiles; IndexOnly inlines none
	MaxFileBytes int      `json:"max_file_bytes,omitempty"`
	IndexOnly    bool     `json:"index_only,omitempty"`
}

// Packed is the built prompt and the lines worth telling the user (coverage, dropped files).
type Packed struct {
	Prompt string
	Notes  []string
	Left   []string // files left out for the byte budget or prompt cap
}

// maxFiles is the inlined-file cap: 0 for an index-only run, else s.MaxFiles or the default.
func maxFiles(s Spec) int {
	switch {
	case s.IndexOnly:
		return 0
	case s.MaxFiles <= 0:
		return DefaultMaxFiles
	}
	return s.MaxFiles
}

// CollectSpec gathers the task-independent workspace Context for s in cwd under budget bytes.
func CollectSpec(ctx context.Context, s Spec, cwd string, budget int) (Context, error) {
	files, err := changedOrListed(ctx, s, cwd)
	if err != nil {
		return Context{}, err
	}
	return Collect(ctx, cwd, s.Dirs, files, maxFiles(s), s.MaxFileBytes, budget)
}

// BuildFrom fits task around an immutable collected Context without mutating it.
func BuildFrom(s Spec, task string, collected Context, budget int) (Packed, error) {
	prompt, collected, dropped, err := fit(func(c Context) string {
		if s.Index {
			return task + "\n\n" + indexPrompt(c)
		}
		return task
	}, collected, budget)
	if err != nil {
		return Packed{}, err
	}
	p := Packed{Prompt: prompt}
	for _, sk := range collected.Skipped {
		if sk.Reason == "budget-exceeded" || sk.Reason == "prompt-cap" {
			p.Left = append(p.Left, sk.Path)
		}
	}
	p.Notes = append(p.Notes, coverageNotes(collected, budget)...)
	if len(dropped) > 0 {
		p.Notes = append(p.Notes, fmt.Sprintf("pack: prompt over %d KB; left out whole files: %s", budget/1024, strings.Join(dropped, ", ")))
	}
	return p, nil
}

// Build inlines s's files from cwd around task, the whole rendered prompt fitted under budget bytes.
func Build(ctx context.Context, s Spec, task, cwd string, budget int) (Packed, error) {
	collected, err := CollectSpec(ctx, s, cwd, budget)
	if err != nil {
		return Packed{}, err
	}
	return BuildFrom(s, task, collected, budget)
}

// changedOrListed returns s.Files plus files changed vs HEAD when s.Diff is set; a git failure is a usage error.
func changedOrListed(ctx context.Context, s Spec, cwd string) ([]string, error) {
	files := append([]string{}, s.Files...)
	if !s.Diff {
		return files, nil
	}
	changed, err := changedFiles(ctx, cwd)
	if err != nil {
		return nil, fmt.Errorf("--diff: %w", err)
	}
	if len(changed) == 0 {
		return nil, errors.New("--diff: nothing changed vs HEAD to inline (deleted files are skipped); pass --dirs or --files")
	}
	for _, p := range changed {
		files = append(files, transcript.GlobLiteral(p)) // literal paths: a `page[1].go` must match only itself
	}
	return files, nil
}

// changedFiles lists tracked files changed against HEAD (staged, unstaged, untracked); a git error returns its stderr.
func changedFiles(ctx context.Context, root string) ([]string, error) {
	var all []string
	for _, args := range [][]string{
		// --relative matches ls-files's cwd-relative output, so a subdirectory run doesn't mix bases.
		{"diff", "--name-only", "--diff-filter=d", "-z", "--relative", "HEAD"},
		{"ls-files", "--others", "--exclude-standard", "-z"},
	} {
		out, err := proc.GitNUL(ctx, root, args...)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("git -C %s %s: %w", root, strings.Join(args, " "), ctx.Err())
			}
			return nil, err
		}
		all = append(all, out...) // -z: raw names, never quoted or newline-split
	}
	seen := map[string]bool{}
	var uniq []string
	for _, p := range all {
		if !seen[p] {
			seen[p] = true
			uniq = append(uniq, p)
		}
	}
	return uniq, nil
}

// fit moves trailing files to Skipped ("prompt-cap"), then trims the inventory (Omitted), until under limit.
func fit(task func(Context) string, ctx Context, limit int) (string, Context, []string, error) {
	var dropped []string
	for {
		prompt := prompt(task(ctx), ctx)
		excess := len(prompt) - limit
		if excess > 0 && len(ctx.Included) == 0 && len(ctx.Skipped) > 0 {
			ctx = trimSkipped(ctx, excess)
			continue
		}
		if excess > 0 && len(ctx.Included) == 0 {
			return prompt, ctx, dropped, fmt.Errorf("pack: task and file inventory alone are %d bytes, over the %d byte cap; shorten the task or pack fewer paths", len(prompt), limit)
		}
		if excess <= 0 {
			return prompt, ctx, dropped, nil
		}
		inc := append([]IncludedFile(nil), ctx.Included...)
		skipped := append([]SkippedFile(nil), ctx.Skipped...)
		for freed := 0; freed < excess && len(inc) > 0; {
			f := inc[len(inc)-1]
			inc = inc[:len(inc)-1]
			skipped = append(skipped, SkippedFile{f.Path, "prompt-cap"})
			dropped = append(dropped, f.Path)
			freed += len(promptBlock(f)) + 2 + len(inventoryLine(f)) // its block, separator and inventory line
		}
		ctx.Included, ctx.Skipped = inc, skipped
	}
}

// coverageNotes is the coverage warning plus, when the inventory was trimmed, what it dropped.
func coverageNotes(c Context, budget int) (notes []string) {
	if w := coverageWarning(c); w != "" {
		notes = append(notes, w)
	}
	if c.Omitted > 0 {
		notes = append(notes, fmt.Sprintf("pack: path inventory over %d KB; listed %d paths, left %d out", budget/1024, len(c.Skipped), c.Omitted))
	}
	return notes
}

// trimSkipped cuts trailing skipped paths from the inventory, about excess bytes of them, and counts them in Omitted.
func trimSkipped(ctx Context, excess int) Context {
	n := len(ctx.Skipped)
	for freed := 0; freed < excess && n > 0; n-- {
		freed += len(ctx.Skipped[n-1].Path) + len(ctx.Skipped[n-1].Reason) + 6
	}
	ctx.Omitted += len(ctx.Skipped) - n
	ctx.Skipped = ctx.Skipped[:n]
	return ctx
}

func inventoryLine(f IncludedFile) string {
	return fmt.Sprintf("- %s | %s | %d bytes | truncated=%t\n", f.Path, f.MediaType, f.Bytes, f.Truncated)
}

func promptBlock(f IncludedFile) string {
	var b strings.Builder
	b.Grow(blockSize(f))
	writeBlock(&b, f)
	return b.String()
}

// blockSize is promptBlock's length less quoting overhead; Grow's hint, not a bound.
func blockSize(f IncludedFile) int { return len(f.Content) + len(f.Path) + len(f.MediaType) + 64 }

func writeBlock(b *strings.Builder, f IncludedFile) {
	b.WriteString("<file path=")
	b.WriteString(strconv.Quote(f.Path))
	b.WriteString(" media_type=")
	b.WriteString(strconv.Quote(f.MediaType))
	b.WriteString(" truncated=")
	b.WriteString(strconv.Quote(strconv.FormatBool(f.Truncated)))
	b.WriteByte('>')
	b.WriteString(f.Content)
	b.WriteString("</file>")
}

// prompt renders the context inventory + inline files + task into the prompt template.
func prompt(task string, ctx Context) string {
	inv := inventoryText(ctx)
	var b strings.Builder
	b.Grow(blocksSize(ctx))
	writeBlocks(&b, ctx)
	// Task and constraints lead: agy caps its input and cuts the tail, which must never be the question.
	return assets.PackPrompt(task, inv, b.String())
}

func blocksSize(ctx Context) (n int) {
	for _, f := range ctx.Included {
		n += blockSize(f) + 2
	}
	return n
}

// inventoryText lists the included and skipped files, one line each.
func inventoryText(ctx Context) string {
	var included, skipped []string
	for _, f := range ctx.Included {
		included = append(included, inventoryLine(f))
	}
	for _, s := range ctx.Skipped {
		skipped = append(skipped, fmt.Sprintf("- %s (%s)\n", s.Path, s.Reason))
	}
	return assets.PackInventory(included, skipped, ctx.Omitted)
}

// writeBlocks joins the included files' payload blocks.
func writeBlocks(b *strings.Builder, ctx Context) {
	if len(ctx.Included) == 0 {
		b.WriteString(assets.PackNoFiles())
		return
	}
	for i, f := range ctx.Included {
		if i > 0 {
			b.WriteString("\n\n")
		}
		writeBlock(b, f)
	}
}

// Structured path index: a nested JSON tree names every matched path at a fraction of inlining's tokens.

// indexLeaf is what the model needs to decide whether a file is worth pulling.
type indexLeaf struct {
	Bytes int    `json:"bytes,omitempty"`
	Body  string `json:"body,omitempty"` // "inlined" | the skip reason — why the content is or isn't present
}

// index renders ctx as a nested directory tree in JSON, including skipped files (with their reason).
func index(ctx Context) string {
	root := map[string]any{}
	for _, f := range ctx.Included {
		insertPath(root, f.Path, indexLeaf{Bytes: f.Bytes, Body: "inlined"})
	}
	for _, f := range ctx.Skipped {
		insertPath(root, f.Path, indexLeaf{Body: f.Reason})
	}
	data, err := json.MarshalIndent(root, "", " ")
	if err != nil {
		return "{}"
	}
	return string(data)
}

// insertPath nests leaf under its path segments; a segment colliding with an existing leaf is left alone.
func insertPath(root map[string]any, path string, leaf indexLeaf) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	node := root
	for i, p := range parts {
		if i == len(parts)-1 {
			if _, taken := node[p]; !taken {
				node[p] = leaf
			}
			return
		}
		child, ok := node[p].(map[string]any)
		if !ok {
			if _, taken := node[p]; taken {
				return // a file and a directory share a name — keep the first, skip the second
			}
			child = map[string]any{}
			node[p] = child
		}
		node = child
	}
}

// indexPrompt renders the index as a prompt section, framing it as a routing map, not data to summarize.
func indexPrompt(ctx Context) string {
	return assets.PackIndex(index(ctx))
}

// coverageWarning is a one-line summary of what a sweep left out, with its distinct skip reasons; "" when nothing was.
func coverageWarning(ctx Context) string {
	if len(ctx.Skipped) == 0 {
		return ""
	}
	var kb int
	for _, f := range ctx.Included {
		kb += len(f.Content)
	}
	kb /= 1024
	total := len(ctx.Included) + len(ctx.Skipped)
	return assets.PackCoverageWarning(assets.PackCoverage{Included: len(ctx.Included), Total: total, KB: kb,
		Skipped: len(ctx.Skipped), Reasons: strings.Join(sortedSkipReasons(ctx), ", ")})
}

// sortedSkipReasons summarizes why files were left out, so an operator can widen the right knob.
func sortedSkipReasons(ctx Context) []string {
	counts := map[string]int{}
	for _, f := range ctx.Skipped {
		counts[f.Reason]++
	}
	out := make([]string, 0, len(counts))
	for reason := range counts {
		out = append(out, reason)
	}
	sort.Strings(out)
	return out
}
