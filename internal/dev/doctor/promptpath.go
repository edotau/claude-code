// promptPath audits the instruction path a session follows (CLAUDE.md, rules, skills, agents).

package doctor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/hooks/docs"
	"github.com/edotau/claude-code/internal/hooks/memhook"
	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentconfig/project"
)

const claudeMDCap = 200

// Probe payload for H7; the hooks only read it, the session id is a fixed name.
const probeSession, probePrompt, probeRecallHits = "doctor-prompts-probe", "plan memory recall probe", 8

var (
	backtickPath = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("`((?:rules|skills|agents|commands|workflows|plans|internal|cmd)/[A-Za-z0-9_./-]+)`")
	})
	symPair = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("`([A-Za-z_][A-Za-z0-9_.]*)` \\(`([A-Za-z0-9_./-]+\\.go)`\\)")
	})
	modelOK   = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`) })
	namedPath = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?:^|[\\s(\\[\"'`])((?:~|/)[A-Za-z0-9._@+/~-]*[A-Za-z0-9_])")
	})
)

// Seams for H7: production runs the real hooks and a scratch render; tests swap them for fixtures.
var (
	memoryStart  = memhook.StartText // side-effect free: an audit must not scaffold, spawn or consume
	memoryRecall = recallProbe
	agentsRender = project.CheckFreshRender
)

func promptPath(root string) []check {
	docs := instructionDocs(root)
	return []check{
		hop("H1 CLAUDE.md", claudeMD(root)),
		softHop("H1 docs/INDEX.md", indexStale(root)),
		softHop("H1 instruction-index shapes", shapeFindings(root, "instruction-index")),
		hop("H2 rules", rules(root)),
		softHop("H2 rule shapes", shapeFindings(root, "rule")),
		hop("H3 skills", skills(root)),
		softHop("H3 skill shapes", skillShapes(root)),
		hop("H4 plan template", planTemplate(root)),
		softHop("H5 command shapes", shapeFindings(root, "command")),
		hop("H6 agents", agents(root)),
		hop("H7 session prompts", sessionPrompts(root)),
		hop("H8 path refs", docPathRefs(root, docs)),
		softHop("H8 links and pointers", docLinks(root, docs)),
		softHop("H8 byte caps", docSizes(root, docs)),
		hop("H8 command frontmatter", commandFrontmatter(root, docs)),
		hop("H8 required wording", requiredWording(root)),
		softHop("H8 forbidden words", forbiddenWords(docs)),
	}
}

func hop(name string, findings []string) check {
	if len(findings) == 0 {
		return check{Name: name, OK: true, Hard: true, Detail: "ok"}
	}
	return check{Name: name, Hard: true, Detail: strings.Join(findings, "\n")}
}

// softHop is hop for advisory findings: a soft "warn" row, never a doctor failure.
func softHop(name string, findings []string) check {
	if len(findings) == 0 {
		return check{Name: name, OK: true, Detail: "ok"}
	}
	return check{Name: name, Detail: fmt.Sprintf("warn %d advisory finding(s)\n%s", len(findings), strings.Join(findings, "\n"))}
}

// indexStale reports an absent or out-of-date docs/INDEX.md as one finding.
func indexStale(root string) []string {
	rel := "docs/INDEX.md"
	if !paths.FileExists(instruction.IndexFile(root)) {
		return []string{rel + ":1: missing (fix with `claude-code index --write`)"}
	}
	if _, stale, err := instruction.Stale(root); err != nil {
		return []string{fmt.Sprintf("%s:1: cannot render: %v (fix at the instruction sources)", rel, err)}
	} else if stale {
		return []string{rel + ":1: stale (fix with `claude-code index --write`)"}
	}
	return nil
}

func lines(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return strings.Split(string(b), "\n"), nil
}

func claudeMD(root string) []string {
	ls, err := lines(filepath.Join(root, "CLAUDE.md"))
	if err != nil {
		return []string{unreadable("CLAUDE.md", err)}
	}
	var out []string
	n := len(ls)
	if ls[n-1] == "" { // the final element after a trailing newline is not a line
		n--
	}
	if n > claudeMDCap {
		out = append(out, fmt.Sprintf("CLAUDE.md:%d: %d lines exceeds the %d cap (fix at CLAUDE.md)", n, n, claudeMDCap))
	}
	backtick := backtickPath()
	for i, l := range ls {
		for _, m := range backtick.FindAllStringSubmatch(l, -1) {
			if p := strings.TrimRight(m[1], "/"); !strings.ContainsAny(p, "*<>") && !paths.FileExists(filepath.Join(root, p)) && !gitIgnored(root, m[1]) {
				out = append(out, fmt.Sprintf("CLAUDE.md:%d: `%s` does not exist (fix at CLAUDE.md)", i+1, m[1]))
			}
		}
	}
	return out
}

func unreadable(rel string, err error) string {
	return fmt.Sprintf("%s:1: unreadable: %v (fix at %s)", rel, err, rel)
}

// gitIgnored reports a path .gitignore covers (e.g. skills/synced/); keep the trailing / so dir-only patterns match.
func gitIgnored(root, rel string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := proc.RunGitInherit(ctx, root, "check-ignore", "-q", "--no-index", rel)
	return err == nil
}

func rules(root string) []string {
	files, _ := filepath.Glob(filepath.Join(root, "rules", "*", "*.md"))
	more, _ := filepath.Glob(filepath.Join(root, "rules", "*", "*", "*.md"))
	var out []string
	idx := goFiles(root)
	for _, f := range append(files, more...) {
		rel, _ := filepath.Rel(root, f)
		ls, err := lines(f)
		if err != nil {
			out = append(out, unreadable(rel, err))
			continue
		}
		if _, ok := frontMatter(strings.Join(ls, "\n"))["paths"]; !ok && !strings.HasPrefix(rel, "rules/standards/") {
			out = append(out, rel+":1: no `paths:` frontmatter (fix at "+rel+")")
		}
		out = append(out, symbolPairs(root, rel, ls, idx)...)
	}
	return out
}

// symbolPairs checks every `sym` (`file.go`) pair names an existing file that contains the symbol.
func symbolPairs(root, rel string, ls []string, idx map[string][]string) []string {
	var out []string
	pair := symPair()
	for i, l := range ls {
		for _, m := range pair.FindAllStringSubmatch(l, -1) {
			if why := symbolMiss(root, m[2], m[1], idx); why != "" {
				out = append(out, fmt.Sprintf("%s:%d: %s (fix at %s)", rel, i+1, why, rel))
			}
		}
	}
	return out
}

// symbolMiss says why sym is not in src (a bare name resolves through idx), or "" if a candidate has it as a whole word
func symbolMiss(root, src, sym string, idx map[string][]string) string {
	var cands []string
	switch {
	case !strings.Contains(src, "/"):
		cands = idx[src]
	case paths.FileExists(filepath.Join(root, src)):
		cands = []string{filepath.Join(root, src)}
	}
	if len(cands) == 0 {
		return fmt.Sprintf("`%s` does not exist", src)
	}
	short := regexp.MustCompile(`\b` + regexp.QuoteMeta(sym[strings.LastIndex(sym, ".")+1:]) + `\b`)
	for _, c := range cands {
		b, err := os.ReadFile(c)
		if err != nil {
			return fmt.Sprintf("`%s` unreadable: %v", src, err)
		}
		if short.Match(b) {
			return ""
		}
	}
	return fmt.Sprintf("`%s` not found in `%s`", sym, src)
}

// goFiles indexes the .go files under internal/ and cmd/ by base name, walked once per audit.
func goFiles(root string) map[string][]string {
	idx := map[string][]string{}
	for _, dir := range []string{"internal", "cmd"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, ".go") {
				idx[d.Name()] = append(idx[d.Name()], p)
			}
			return nil
		})
	}
	return idx
}

func skills(root string) []string {
	dirs, _ := filepath.Glob(filepath.Join(root, "skills", "*", "SKILL.md"))
	var out []string
	for _, f := range dirs {
		dir := filepath.Base(filepath.Dir(f))
		if dir == "synced" || isSymlink(filepath.Dir(f)) {
			continue
		}
		rel, _ := filepath.Rel(root, f)
		b, err := os.ReadFile(f)
		if err != nil {
			out = append(out, unreadable(rel, err))
			continue
		}
		out = append(out, frontName(frontMatter(string(b)), rel, dir)...)
	}
	return out
}

// skillShapes checks every skill against the shape table; the name rule is H3's hard row, so it is left out here.
func skillShapes(root string) []string {
	shape, ok := assets.ShapeByID("skill")
	if !ok {
		return nil
	}
	var out []string
	for _, f := range shape.Files(root) {
		b, err := os.ReadFile(f)
		if isSymlink(filepath.Dir(f)) || err != nil {
			continue // a symlinked dir is the user's own skill; an unreadable one is H3's finding
		}
		for _, fd := range shape.Validate(f, b) {
			if rel, _ := filepath.Rel(root, fd.Path); fd.Rule != "fm-stem" { // a companion finding names its own file
				out = append(out, fmt.Sprintf("%s:1: [%s] %s (fix at %s)", rel, fd.Rule, fd.Msg, rel))
			}
		}
	}
	return out
}

// shapeFindings formats advisory checks for a table row; hard rows retain their own checks.
func shapeFindings(root, id string) []string {
	shape, ok := assets.ShapeByID(id)
	if !ok {
		return nil
	}
	var out []string
	for _, f := range shape.Files(root) {
		b, err := os.ReadFile(f)
		if err != nil {
			continue // hard rows report unreadable files
		}
		for _, fd := range shape.Validate(f, b) {
			rel, _ := filepath.Rel(root, fd.Path)
			out = append(out, fmt.Sprintf("%s:1: [%s] %s (fix at %s)", rel, fd.Rule, fd.Msg, rel))
		}
	}
	return out
}

func isSymlink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

// frontMatter is the parsed "---" block at the top of text, empty when there is none.
func frontMatter(text string) map[string]any {
	fm, _ := textutil.ParseFrontmatter(text)
	return fm
}

func frontName(fm map[string]any, rel, want string) []string {
	name, _ := fm["name"].(string)
	if name == "" {
		return []string{rel + ":1: missing name (fix at " + rel + ")"}
	}
	if name != want {
		return []string{fmt.Sprintf("%s:1: name %q != %q (fix at %s)", rel, name, want, rel)}
	}
	return nil
}

func agents(root string) []string {
	files, _ := filepath.Glob(filepath.Join(root, "agents", "*.md"))
	var out []string
	for _, f := range files {
		rel, _ := filepath.Rel(root, f)
		stem := strings.TrimSuffix(filepath.Base(f), ".md")
		b, err := os.ReadFile(f)
		if err != nil {
			out = append(out, unreadable(rel, err))
			continue
		}
		fm := frontMatter(string(b))
		out = append(out, frontName(fm, rel, stem)...)
		if desc, _ := fm["description"].(string); desc == "" {
			out = append(out, rel+":1: no description (fix at "+rel+")")
		}
		if model, _ := fm["model"].(string); model != "" && !modelOK().MatchString(model) {
			out = append(out, fmt.Sprintf("%s:1: model %q invalid (fix at %s)", rel, model, rel))
		}
	}
	return out
}

// planTemplate checks the plan template carries every heading the plan gate requires.
func planTemplate(root string) []string {
	path := plans.TemplatePath(root)
	rel, _ := filepath.Rel(root, path)
	ls, err := lines(path)
	if err != nil {
		return []string{unreadable(rel, err)}
	}
	var out []string
	for _, want := range docs.PlanTemplateHeadings() {
		if !hasHeading(ls, want) {
			out = append(out, fmt.Sprintf("%s:1: template lacks %q (fix at %s)", rel, want, rel))
		}
	}
	return out
}

func hasHeading(ls []string, want string) bool {
	return slices.ContainsFunc(ls, func(l string) bool {
		t := strings.TrimSpace(l)
		return t == want || strings.HasPrefix(t, want+" ")
	})
}

// workflows reports saved-workflow doc and helper-block drift, each as file:1 with its origin.
// recallProbe is the memory-recall text for the probe prompt, read-only: it would consume the hook's seen-state/log.
func recallProbe(prompt string) (string, error) {
	hits := memory.SearchBank(prompt, probeRecallHits)
	var blocks []string
	for _, h := range hits {
		if h.Bank != "archive" { // rotated history may name paths that are gone, or another machine's
			blocks = append(blocks, h.Block)
		}
	}
	return strings.Join(blocks, "\n"), nil
}

// sessionPrompts runs memory-start and memory-recall on the probe payload and checks they render cleanly.
func sessionPrompts(root string) []string {
	start := &core.Input{SessionID: probeSession, CWD: root, HookEventName: "SessionStart", Source: "startup"}
	var out []string
	out = append(out, missingPaths("memory-start", memoryStart(start).Context)...)
	if recall, err := memoryRecall(probePrompt); err != nil {
		out = append(out, fmt.Sprintf("memory-recall:1: probe failed: %v (fix at the memory store)", err))
	} else {
		out = append(out, missingPaths("memory-recall", recall)...)
	}
	if err := agentsRender(root); err != nil {
		out = append(out, fmt.Sprintf("agents projection: %v (fix at agents/ or CLAUDE.md)", err))
	}
	return out
}

// missingPaths returns one finding per absolute or ~ path the hook context names that does not exist.
func missingPaths(hook, ctx string) []string {
	return missingPathsOn(hook, ctx, runtime.GOOS, paths.ExpandHome("~"))
}

// missingPathsOn is missingPaths with the OS and this machine's home root passed in, so tests can drive both.
func missingPathsOn(hook, ctx, goos, home string) []string {
	var out []string
	for _, ix := range namedPath().FindAllStringSubmatchIndex(ctx, -1) {
		name := ctx[ix[2]:ix[3]]
		if isPlaceholder(pathToken(ctx[ix[2]:])) {
			continue // a template like <lens>, a glob or a YYYY-MM-DD name, not a path to stat
		}
		p := paths.ExpandHome(name)
		if p == name && (p == "~" || strings.HasPrefix(p, "~/")) {
			out = append(out, fmt.Sprintf("%s:1: context names %s but the home directory cannot be resolved", hook, name))
			continue
		}
		if foreignHome(p, home, goos) {
			continue // a shared memory bank names the other OS's home (WSL /home on macOS, /Users on Linux)
		}
		if home != "" && strings.HasPrefix(p, strings.TrimSuffix(home, "/")+"/worktrees/") {
			continue // a linked worktree is removed when its lane lands; a note that names one is not stale
		}
		if top, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/"); func() bool { _, err := os.Stat("/" + top); return err != nil }() {
			continue // a URL route like /serving-endpoints or /chat/completions, not a filesystem path
		}
		if _, err := os.Stat(p); err != nil {
			out = append(out, fmt.Sprintf("%s:1: context names %s which does not exist (fix at the memory entry that names it)", hook, name))
		}
	}
	return out
}

// foreignHome reports an absolute path under another OS's home root and outside this machine's home.
func foreignHome(p, home, goos string) bool {
	if !strings.HasPrefix(p, "/") || (home != "~" && home != "" && strings.HasPrefix(p, strings.TrimSuffix(home, "/")+"/")) {
		return false
	}
	switch goos {
	case "darwin":
		return strings.HasPrefix(p, "/home/")
	case "linux":
		return strings.HasPrefix(p, "/Users/")
	case "windows":
		return strings.HasPrefix(p, "/home/") || strings.HasPrefix(p, "/Users/")
	}
	return false
}

// pathToken is the whole path word at the start of s; namedPath stops at the first placeholder character.
func pathToken(s string) string {
	if i := strings.IndexAny(s, " \t\r\n`\"')]"); i >= 0 {
		return s[:i]
	}
	return s
}

var placeholderRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[*?]|<[^>]*>|\{[^}]*\}`) })

var datePartRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|[^A-Za-z0-9])(?:YYYY|MM|DD)(?:[^A-Za-z0-9]|$)`)
})

// isPlaceholder: <...>, {...}, a * or ? glob, or a YYYY/MM/DD segment of the file name.
func isPlaceholder(tok string) bool {
	if !strings.ContainsAny(tok, "*?<{") {
		base := filepath.Base(tok)
		if !strings.Contains(base, "YYYY") && !strings.Contains(base, "MM") && !strings.Contains(base, "DD") {
			return false
		}
	}
	return placeholderRE().MatchString(tok) || datePartRE().MatchString(filepath.Base(tok))
}

// promptDoc is one instruction file; prose has its fenced lines blanked so line numbers still match.
type promptDoc struct {
	rel   string
	prose []string
}

var (
	topDirPath = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("`((?:rules|skills|agents|commands|internal|cmd|docs)/[A-Za-z0-9_./-]*[A-Za-z0-9_])/?`")
	})
	mdLink   = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\]\(([^)\s]+)\)`) })
	mdArrow  = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile("`([A-Za-z0-9_./-]+\\.md)` → ") })
	mdLabel  = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\s*(?:[-*] )?\*\*([^*]+?)[:.]?\*\*`) })
	mdHead   = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^#{1,6}\s+(.+?)\s*#*\s*$`) })
	bannedRE = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)\b(flawless|fully eliminates|leverage|synergy|essentially|simply|it is important to note|quick and rapid)\b`)
	})
)

// docCaps are byte caps by file kind, first match wins; set above today's sizes so only outliers show.
var docCaps = []struct {
	prefix, suffix string
	max            int
}{
	{"CLAUDE.md", "", 12000}, {"rules/", "", 25000}, {"skills/", "/SKILL.md", 12000}, {"skills/", "", 16000},
	{"agents/", "", 12000}, {"commands/", "", 5000}, {"internal/assets/brief/", "", 6000},
}

// commandKeys is the frontmatter key set every commands/*.md file uses today.
var commandKeys = []string{"description", "argument-hint", "disable-model-invocation", "allowed-tools"}

// requiredPhrases maps a template to the wording it must keep.
var requiredPhrases = map[string]string{
	"internal/assets/brief/brief.tmpl": "run no test of any shape",
	"internal/assets/brief/lens.tmpl":  "Mode: read-only review",
}

func instructionDocs(root string) []promptDoc {
	rels := []string{"CLAUDE.md"}
	_ = filepath.WalkDir(filepath.Join(root, "rules"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".md") {
			rel, _ := filepath.Rel(root, p)
			rels = append(rels, filepath.ToSlash(rel))
		}
		return nil
	})
	for _, g := range []string{"skills/*/SKILL.md", "skills/*/references/*.md", "agents/*.md", "commands/*.md", "internal/assets/brief/*.tmpl"} {
		m, _ := filepath.Glob(filepath.Join(root, g))
		for _, p := range m {
			rel, _ := filepath.Rel(root, p)
			if rel = filepath.ToSlash(rel); !strings.HasPrefix(rel, "skills/synced/") && !isSymlink(filepath.Join(root, strings.SplitN(rel, "/", 3)[0], strings.SplitN(rel, "/", 3)[1])) {
				rels = append(rels, rel)
			}
		}
	}
	var out []promptDoc
	for _, rel := range rels {
		if ls, err := lines(filepath.Join(root, rel)); err == nil {
			out = append(out, promptDoc{rel, unfenced(ls)})
		}
	}
	return out
}

func unfenced(ls []string) []string {
	out, fence := make([]string, len(ls)), false
	for i, l := range ls {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			fence = !fence
		} else if !fence {
			out[i] = l
		}
	}
	return out
}

// docFindings runs fn over every non-blank prose line and formats its messages as file:line findings.
func docFindings(docs []promptDoc, fn func(d promptDoc, l string) []string) []string {
	var out []string
	for _, d := range docs {
		for i, l := range d.prose {
			for _, msg := range fn(d, l) {
				out = append(out, fmt.Sprintf("%s:%d: %s (fix at %s)", d.rel, i+1, msg, d.rel))
			}
		}
	}
	return out
}

func docPathRefs(root string, docs []promptDoc) []string {
	return docFindings(docs, func(d promptDoc, l string) (out []string) {
		for _, m := range topDirPath().FindAllStringSubmatch(l, -1) {
			if !isPlaceholder(m[1]) && !paths.FileExists(filepath.Join(root, m[1])) && !gitIgnored(root, m[1]) {
				out = append(out, fmt.Sprintf("`%s` does not exist", m[1]))
			}
		}
		return out
	})
}

// headingCache returns each file's headings and bold list labels (pointers may name "R22 Performance"), read once.
func headingCache(root string) func(rel string) []string {
	heads := map[string][]string{}
	return func(rel string) []string {
		if h, ok := heads[rel]; ok {
			return h
		}
		ls, _ := lines(filepath.Join(root, rel))
		h := []string{}
		for _, l := range unfenced(ls) {
			if m := mdHead().FindStringSubmatch(l); m != nil {
				h = append(h, m[1])
			} else if m := mdLabel().FindStringSubmatch(l); m != nil {
				h = append(h, m[1])
			}
		}
		heads[rel] = h
		return h
	}
}

// arrowMiss checks every `file.md` → Heading pointer on a line; a bare "→ Heading" is not checked.
func arrowMiss(root, rel, l string, headingsOf func(string) []string) (out []string) {
	for _, ix := range mdArrow().FindAllStringSubmatchIndex(l, -1) {
		name, rest := l[ix[2]:ix[3]], l[ix[1]:]
		target := filepath.ToSlash(filepath.Clean(name))
		if !paths.FileExists(filepath.Join(root, target)) {
			target = filepath.ToSlash(filepath.Join(filepath.Dir(rel), target))
		}
		if paths.FileExists(filepath.Join(root, target)) && !startsWithHeading(rest, headingsOf(target)) {
			out = append(out, fmt.Sprintf("`%s` has no heading matching %q", name, strings.TrimSpace(rest)))
		}
	}
	return out
}

// docLinks checks Markdown links with their #anchors and the `file.md` → Heading pointers.
func docLinks(root string, docs []promptDoc) []string {
	headingsOf := headingCache(root)
	return docFindings(docs, func(d promptDoc, l string) (out []string) {
		for _, m := range mdLink().FindAllStringSubmatch(l, -1) {
			if msg := linkMiss(root, d.rel, m[1], headingsOf); msg != "" {
				out = append(out, msg)
			}
		}
		return append(out, arrowMiss(root, d.rel, l, headingsOf)...)
	})
}

func linkMiss(root, rel, href string, headingsOf func(string) []string) string {
	if strings.Contains(href, "://") || strings.HasPrefix(href, "mailto:") || strings.ContainsAny(href, "<{") {
		return ""
	}
	file, anchor, _ := strings.Cut(href, "#")
	target := rel
	if file != "" {
		target = filepath.ToSlash(filepath.Join(filepath.Dir(rel), file))
	}
	if !paths.FileExists(filepath.Join(root, target)) {
		return fmt.Sprintf("link %q does not resolve", href)
	}
	if anchor != "" && strings.HasSuffix(target, ".md") && !slices.ContainsFunc(headingsOf(target), func(h string) bool { return slug(h) == anchor }) {
		return fmt.Sprintf("link %q names no heading in %s", href, target)
	}
	return ""
}

var slugDrop = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[^\p{L}\p{N} _-]`) })

// slug is the GitHub heading anchor: lower case, punctuation dropped, spaces to hyphens.
func slug(h string) string {
	return strings.ReplaceAll(slugDrop().ReplaceAllString(strings.ToLower(h), ""), " ", "-")
}

// startsWithHeading: the pointer's first word is a word of a heading or bold label; prose often follows unmarked.
func startsWithHeading(rest string, heads []string) bool {
	words := strings.Fields(strings.ToLower(strings.ReplaceAll(rest, "`", "")))
	if len(words) == 0 {
		return false
	}
	first := strings.TrimRight(words[0], ".,;:()|")
	return first != "" && slices.ContainsFunc(heads, func(h string) bool {
		hw := strings.Fields(strings.ToLower(strings.ReplaceAll(h, "`", "")))
		return slices.ContainsFunc(hw, func(w string) bool { return strings.TrimRight(w, ".,;:()|") == first })
	})
}

func docSizes(root string, docs []promptDoc) []string {
	var out []string
	for _, d := range docs {
		fi, err := os.Stat(filepath.Join(root, d.rel))
		for _, c := range docCaps {
			if err == nil && strings.HasPrefix(d.rel, c.prefix) && strings.HasSuffix(d.rel, c.suffix) {
				if fi.Size() > int64(c.max) {
					out = append(out, fmt.Sprintf("%s:1: %d bytes exceeds the %d cap (fix at %s)", d.rel, fi.Size(), c.max, d.rel))
				}
				break
			}
		}
	}
	return out
}

// commandFrontmatter limits commands/*.md keys to those in use today; the line cap is the command shape's.
func commandFrontmatter(root string, docs []promptDoc) []string {
	var out []string
	for _, d := range docs {
		b, err := os.ReadFile(filepath.Join(root, d.rel))
		if !strings.HasPrefix(d.rel, "commands/") || err != nil {
			continue
		}
		for k := range frontMatter(string(b)) {
			if !slices.Contains(commandKeys, k) {
				out = append(out, fmt.Sprintf("%s:1: frontmatter key %q is not one of %v (fix at %s)", d.rel, k, commandKeys, d.rel))
			}
		}
	}
	slices.Sort(out)
	return out
}

func requiredWording(root string) []string {
	var out []string
	for rel, want := range requiredPhrases {
		if b, err := os.ReadFile(filepath.Join(root, rel)); err != nil || !strings.Contains(string(b), want) {
			out = append(out, fmt.Sprintf("%s:1: lacks required wording %q (fix at %s)", rel, want, rel))
		}
	}
	slices.Sort(out)
	return out
}

// writingRule is the rule whose Writing table quotes the banned words.
const writingRule = "rules/standards/quality.md"

func forbiddenWords(docs []promptDoc) []string {
	return docFindings(docs, func(d promptDoc, l string) (out []string) {
		if d.rel == writingRule && strings.HasPrefix(strings.TrimSpace(l), "|") { // the table that lists the words
			return nil
		}
		for _, w := range bannedRE().FindAllString(l, -1) {
			out = append(out, fmt.Sprintf("%s → Writing cuts %q", writingRule, strings.ToLower(w)))
		}
		return out
	})
}
