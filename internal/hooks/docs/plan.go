package docs

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/audit"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// Save files an approved ExitPlanMode plan as <config>/plans/[<repo>/]<date>-<title>.md, reusing a mirrored dest.
func Save(in *core.Input, stderr io.Writer) int {
	responsePath := in.Nested("tool_response", "filePath")
	inputPath := in.Nested("tool_input", "planFilePath")
	plan := approvedPlanBytes(in, responsePath, inputPath, stderr)
	draftPath := paths.AnchorPath(cmp.Or(responsePath, inputPath), in.CWD)
	if len(bytes.TrimSpace(plan)) == 0 {
		if _, err := os.Stat(draftPath); draftPath != "" && os.IsNotExist(err) && isUndatedDraft(draftPath) {
			dropRecord(plans.DestRecordPath(filepath.Base(draftPath)), stderr) // a gone draft's record must not hide its plan
		}
		return core.ExitProceed
	}
	title := planTitle(plan) // from the approved text, before the checklist adds its own heading
	approvedText := plan     // snapshot before withTasks, to compare against the draft's current bytes below
	plan = withTasks(plan)

	dest, ok := "", false
	if draftPath != "" {
		dest, ok = plans.ReadRecordedDest(filepath.Base(draftPath))
	}
	fresh := true
	if !ok {
		dest, fresh = planDestination(in, title, plan, true)
	}
	if !fresh {
		retireDraft(draftPath, approvedText, stderr) // the dated file already holds this plan
		return core.ExitProceed
	}
	if !writeVerifiedPlan(dest, plan, stderr) {
		return core.ExitProceed
	}
	audit.Log(audit.PlanSaved, "save-plan", dest)
	retireDraft(draftPath, approvedText, stderr)
	return core.ExitProceed
}

// approvedPlanBytes prefers the approved plan text, then falls back to the plan scratch files.
func approvedPlanBytes(in *core.Input, responsePath, inputPath string, stderr io.Writer) []byte {
	plan := []byte(in.Nested("tool_input", "plan"))
	if len(plan) == 0 {
		plan = []byte(in.Nested("tool_response", "plan"))
	}
	for _, path := range []string{responsePath, inputPath} {
		if len(plan) != 0 {
			break
		}
		if path != "" {
			var err error
			plan, err = os.ReadFile(paths.AnchorPath(path, in.CWD))
			if err != nil {
				fmt.Fprintf(stderr, "save-plan: %v\n", err)
			}
		}
	}
	return plan
}

// writeVerifiedPlan writes plan to dest and re-reads it; it reports false (after logging) on any failure.
func writeVerifiedPlan(dest string, plan []byte, stderr io.Writer) bool {
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		fmt.Fprintf(stderr, "save-plan: %v\n", err)
		return false
	}
	if err := plans.WriteFile(dest, plan); err != nil {
		fmt.Fprintf(stderr, "save-plan: %v\n", err)
		dropEmptyClaim(dest)
		return false
	}
	// Verify the dated file actually holds the plan before touching the draft it was mirrored from.
	if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, plan) {
		fmt.Fprintf(stderr, "save-plan: verification failed for %s\n", dest)
		dropEmptyClaim(dest)
		return false
	}
	return true
}

// dropEmptyClaim removes the 0-byte placeholder planDestination claimed, so a retry reuses the name.
func dropEmptyClaim(dest string) {
	if fi, err := os.Stat(dest); err == nil && fi.Size() == 0 {
		if err := os.Remove(dest); err != nil {
			fmt.Fprintf(os.Stderr, "docs-plan: drop empty claim %s: %v\n", dest, err)
		}
	}
}

// retireDraft removes the mirrored draft and its .dest record once the plan is filed; an edited draft is kept.
func retireDraft(draftPath string, approvedText []byte, stderr io.Writer) {
	if draftPath == "" || !isUndatedDraft(draftPath) {
		return
	}
	record := plans.DestRecordPath(filepath.Base(draftPath))
	removeRecord := func() { dropRecord(record, stderr) }
	switch current, err := os.ReadFile(draftPath); {
	case os.IsNotExist(err):
		removeRecord()
	case err != nil:
		fmt.Fprintf(stderr, "save-plan: %v\n", err)
	case !bytes.Equal(current, approvedText):
		fmt.Fprintf(stderr, "save-plan: draft %s was edited after approval; keeping it\n", draftPath)
		removeRecord()
	default:
		if err := os.Remove(draftPath); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(stderr, "save-plan: %v\n", err)
		}
		removeRecord()
	}
}

// dropRecord removes a draft's .dest record, else truncates it, so Mirror cannot overwrite the approved dated plan.
func dropRecord(record string, stderr io.Writer) {
	err := os.Remove(record)
	if err == nil || os.IsNotExist(err) {
		return
	}
	fmt.Fprintf(stderr, "save-plan: %v; emptying %s so Mirror cannot reuse it\n", err, record)
	if err := os.WriteFile(record, nil, 0o600); err != nil {
		fmt.Fprintf(stderr, "save-plan: could not empty %s: %v\n", record, err)
	}
}

// planHeadings is body's headings in document order; a "#" in a code fence or front matter never yields one.
func planHeadings(body []byte) []textutil.Heading {
	_, body = textutil.StripFrontMatter(body)
	return textutil.Headings(body)
}

// planSlugLine matches the template's "Suggested slug: `name`" line (backticks optional).
var planSlugLine = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile("(?im)^(?:suggested )?slug:\\s*`?([a-z0-9][a-z0-9-]*)`?\\s*$")
})

// planTitle prefers an explicit slug line, else slugs the first heading minus a redundant "Plan:" lead-in.
func planTitle(plan []byte) string {
	if m := planSlugLine().FindSubmatch(plan); m != nil {
		return paths.Slug(string(m[1]), "-", 60, "plan")
	}
	headings := planHeadings(plan)
	if len(headings) == 0 {
		return "plan"
	}
	h := strings.TrimSpace(headings[0].Text)
	if strings.HasPrefix(strings.ToLower(h), "plan:") {
		h = h[len("plan:"):]
	}
	return paths.Slug(h, "", 60, "plan")
}

// draftTarget is tool_input.file_path anchored to cwd; ok reports it names an undated draft.
func draftTarget(in *core.Input) (path string, ok bool) {
	path = paths.AnchorPath(in.Nested("tool_input", "file_path"), in.CWD)
	return path, isUndatedDraft(path)
}

// planDestination picks <date>-<title>.md, then -2.md, …; adopt reuses a candidate already holding content.
func planDestination(in *core.Input, title string, content []byte, adopt bool) (dest string, fresh bool) {
	for p := range datedNames(filepath.Join(planHome(in, in.CWD), time.Now().Format("2006-01-02")+"-"+title)) {
		dest = p
		existing, err := os.ReadFile(p)
		if err != nil {
			if !os.IsNotExist(err) || claimPlanFile(p) {
				return p, true
			}
			continue
		}
		if adopt && bytes.Equal(existing, content) {
			return p, false
		}
	}
	return dest, true // all 99 names taken: reuse the last rather than loop forever
}

// datedNames yields <prefix>.md, <prefix>-2.md, … <prefix>-99.md.
func datedNames(prefix string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for n := 1; n <= 99; n++ {
			name := prefix + ".md"
			if n > 1 {
				name = fmt.Sprintf("%s-%d.md", prefix, n)
			}
			if !yield(name) {
				return
			}
		}
	}
}

// planRepoRoot is cwd's git root; anything under the config dir (the memory store is its own git repo) is the harness.
func planRepoRoot(cwd string) string {
	return cmp.Or(planGitRoot(cwd), cwd)
}

// planHome files by Claude's launch dir (a cd moves cwd, not CLAUDE_PROJECT_DIR; other CLIs inherit it), else fallback.
func planHome(in *core.Input, fallback string) string { return plans.Home(planRoot(in, fallback)) }

// planRoot is the checkout planHome files under.
func planRoot(in *core.Input, fallback string) string {
	if cfg := paths.ConfigDir(); paths.SameFile(planRepoRoot(fallback), cfg) { // a harness plan from any launch dir
		return cfg
	}
	if d := os.Getenv("CLAUDE_PROJECT_DIR"); d != "" && filepath.IsAbs(d) && in.Agent() == core.AgentClaude {
		fallback = d
	}
	return planRepoRoot(fallback)
}

// planGitRoot is planRepoRoot without the cwd fallback: "" when cwd is in no repo.
func planGitRoot(cwd string) string {
	if cfg := paths.ConfigDir(); paths.Within(paths.CanonDeep(cwd), paths.CanonDeep(cfg)) {
		return cfg
	}
	return toplevel(cwd)
}

// claimPlanFile reserves p with an O_EXCL create; false means a peer claimed it first.
func claimPlanFile(p string) bool {
	if os.MkdirAll(filepath.Dir(p), 0o700) != nil {
		return true
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return !os.IsExist(err)
	}
	_ = f.Close() // the O_EXCL create already won the claim; a close error must not lose it
	return true
}

// taskHeadingWord picks the plan headings that become checklist items: phases, steps, parts and tasks.
var taskHeadingWord = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\b(?:Phase|Step|Part|Task|Stage|Milestone)\b`)
})

// withTasks appends a `## Tasks` checklist when the plan has none (a recovery point if a session is lost).
func withTasks(plan []byte) []byte {
	headings := planHeadings(plan)
	if checkboxLine().Match(plan) || hasPlanHeading(headings, templateHeading{level: 2, prefix: "Tasks"}) {
		return plan
	}
	var b bytes.Buffer
	b.Write(bytes.TrimRight(plan, "\n"))
	b.WriteString(assets.PlanTasksHead())
	items := 0
	for _, h := range headings {
		if h.Level < 2 || h.Level > 4 || !taskHeadingWord().MatchString(h.Text) {
			continue
		}
		fmt.Fprintf(&b, "- [ ] %s\n", strings.Trim(h.Text, "*_ "))
		items++
	}
	if items == 0 {
		b.WriteString(assets.PlanTasksEmpty())
	}
	var notes []string
	for _, c := range assets.PlanCloseout() {
		if strings.HasPrefix(c, "- ") {
			notes = append(notes, c)
			continue
		}
		fmt.Fprintf(&b, "- [ ] %s\n", c)
	}
	return withNotes(b.Bytes(), headings, notes)
}

// withNotes adds the process-step bullets to the plan's `## Notes` section, creating it before `## Tasks` when absent.
func withNotes(plan []byte, headings []textutil.Heading, notes []string) []byte {
	at := bytes.Index(plan, []byte(assets.PlanTasksHead()))
	if at < 0 {
		at = len(plan)
	}
	end, lead := at, "\n\n## Notes\n\n"
	for i, h := range headings {
		if h.Level != 2 || !strings.HasPrefix(h.Text, "Notes") {
			continue
		}
		lead = "\n"
		if i+1 < len(headings) && headings[i+1].Level <= 2 {
			if next := bytes.Index(plan, []byte("\n"+strings.Repeat("#", headings[i+1].Level)+" "+headings[i+1].Text)); next >= 0 && next < at {
				end = next
			}
		}
		break
	}
	var out bytes.Buffer // a fresh buffer: appending to the trimmed prefix would overwrite plan's own tail
	out.Write(bytes.TrimRight(plan[:end], "\r\n"))
	out.WriteString(lead + strings.Join(notes, "\n") + "\n\n")
	out.Write(bytes.TrimLeft(plan[end:], "\r\n"))
	return out.Bytes()
}

var checkboxLine = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?m)^\s*[-*] \[[ xX]\] `)
})

// undatedNameRe matches a dated plan file's leading YYYY-MM-DD-; other names directly under plans/ are native drafts.
var undatedNameRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^\d{4}-\d{2}-\d{2}-`)
})

// plansRoot is <config>/plans, the one home of native drafts and dated plans.
func plansRoot() string { return filepath.Join(paths.ConfigDir(), "plans") }

// isUndatedDraft reports whether abs is a markdown file directly under <config>/plans/ not dated or a README.
func isUndatedDraft(abs string) bool {
	base := filepath.Base(abs)
	if !isMarkdownPath(abs) || strings.EqualFold(strings.TrimSuffix(base, filepath.Ext(base)), "readme") || undatedNameRe().MatchString(base) {
		return false
	}
	dir, root := filepath.Clean(filepath.Dir(abs)), filepath.Clean(plansRoot())
	if dir == root {
		return true
	}
	if !strings.EqualFold(filepath.Base(dir), "plans") {
		if fi, err := os.Lstat(dir); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			return false
		}
	}
	return paths.Real(dir) == paths.Real(root)
}

// templateHeading is one section the plan template's requires, matched by level + a text prefix.
type templateHeading struct {
	level  int
	prefix string
	label  string // original "#"-prefixed spelling, for the denial message
}

// PlanTemplateHeadings returns the "#"-prefixed headings the plan template requires.
func PlanTemplateHeadings() []string {
	out := make([]string, len(planTemplateHeadings))
	for i, h := range planTemplateHeadings {
		out[i] = h.label
	}
	return out
}

// planTemplateHeadings are the sections the plan template's requires before a draft is treated as a plan.
var planTemplateHeadings = []templateHeading{
	{1, "Plan:", "# Plan:"},
	{2, "Context", "## Context"},
	{2, "Phases", "## Phases"},
	{2, "Tasks", "## Tasks"},
}

// hasPlanHeading reports whether headings contains one matching want's level and text prefix (any case for the title).
func hasPlanHeading(headings []textutil.Heading, want templateHeading) bool {
	for _, h := range headings {
		if h.Level != want.level || len(h.Text) < len(want.prefix) {
			continue
		}
		if lead := h.Text[:len(want.prefix)]; lead == want.prefix || want.level == 1 && strings.EqualFold(lead, want.prefix) {
			return true
		}
	}
	return false
}

// Gate denies the FIRST write to an undated draft under <config>/plans/ lacking the template headings.
func Gate(in *core.Input, stderr io.Writer) int {
	tool := strings.ToLower(in.ToolName)
	if tool == "apply_patch" { // an Add File hunk is a first write; Update is an Edit, which the gate leaves alone
		for _, e := range in.EditedPaths() {
			if e.Kind != textutil.PatchAdd {
				continue
			}
			if code := gateDraft(paths.AnchorPath(e.Path, in.CWD), e.Body, stderr); code != core.ExitProceed {
				return code
			}
		}
		return core.ExitProceed
	}
	if tool != "" && tool != "write" && tool != "create" {
		return core.ExitProceed
	}
	return gateDraft(paths.AnchorPath(in.Nested("tool_input", "file_path"), in.CWD), in.Nested("tool_input", "content"), stderr)
}

// planGate rewrites a new plan-named markdown at a repo root or docs/ to dest, else runs Gate.
func planGate(in *core.Input, dest string, err error) core.Result {
	if err != nil {
		return core.Result{SystemMessage: assets.HookPlanPathChoose(err.Error())}
	}
	if dest != "" { // a dated dest is never a draft, so this and fixPlanDraft never both rewrite one call
		return rewritePlanPath(in, dest)
	}
	if res, ok := fixPlanDraft(in); ok {
		return res
	}
	var b bytes.Buffer
	if Gate(in, &b) == core.ExitBlock { // a free-form draft is written as is, with the template as a note
		return core.Result{SystemMessage: strings.TrimSpace(b.String())}
	}
	return core.ExitResult(core.ExitProceed, b.String())
}

func rewritePlanPath(in *core.Input, dest string) core.Result {
	from := in.Nested("tool_input", "file_path")
	if in.Agent() != core.AgentClaude {
		return core.Result{SystemMessage: assets.HookPlanPathRedirect(from, strconv.Quote(dest))}
	}
	updated := in.CloneToolInput()
	if updated == nil {
		return core.Result{}
	}
	updated["file_path"] = dest
	msg := assets.HookPlanPathMoved(from, dest)
	return core.Result{UpdatedInput: updated, SystemMessage: msg, Context: msg}
}

// planDest is the dated plans-home path for a first Write of a plan-named markdown at a repo root or docs/.
func planDest(in *core.Input) (string, error) {
	if tool := strings.ToLower(in.ToolName); tool != "write" && tool != "create" {
		return "", nil
	}
	abs := paths.AnchorPath(in.Nested("tool_input", "file_path"), in.CWD)
	if _, err := os.Stat(abs); err == nil || !isMarkdownPath(abs) {
		return "", nil
	}
	if dest, ok, err := strayFolderDest(in, abs); ok || err != nil {
		return dest, err
	}
	return rootPlanDest(in, abs)
}

// rootPlanDest is the dated plan path for a plan-named markdown first written at a repo root or docs/.
func rootPlanDest(in *core.Input, abs string) (string, error) {
	base := filepath.Base(abs)
	if !hasNameToken(base, "plan", "plans") {
		return "", nil
	}
	dir := filepath.Dir(abs)
	root := cmp.Or(planGitRoot(dir), planGitRoot(in.CWD))
	if root == "" { // docs-placement: non-repo paths pass
		return "", nil
	}
	if !paths.SameFile(dir, root) && !paths.SameFile(dir, filepath.Join(root, "docs")) {
		return "", nil
	}
	slug := paths.Slug(strings.TrimSuffix(base, filepath.Ext(base)), "-", 60, "plan")
	return freeDated(filepath.Join(planHome(in, root), time.Now().Format("2006-01-02")+"-"+slug))
}

// strayFolderDest is the dated plans-home path for a file written to another plans/<x>/ folder, skipping taken.
func strayFolderDest(in *core.Input, abs string, taken ...string) (dest string, ok bool, err error) {
	dir := filepath.Dir(abs)
	if !paths.SamePath(filepath.Dir(dir), plansRoot()) || strayExempt(dir) {
		return "", false, nil
	}
	home := planHome(in, in.CWD)
	if paths.SamePath(dir, home) {
		return "", false, nil
	}
	stem := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))
	dated := undatedNameRe().MatchString(stem + "-")
	if !dated && !hasNameToken(filepath.Base(abs), "plan", "plans") {
		return "", false, nil // only plan-shaped files are redirected
	}
	if !dated {
		stem = time.Now().Format("2006-01-02") + "-" + paths.Slug(stem, "-", 60, "plan")
	}
	dest, err = freeDated(filepath.Join(home, stem), taken...)
	return dest, err == nil, err
}

// strayExempt is a plans/<x>/ folder a write may stay in: archive/, home, a repo home, or one holding a dated plan.
func strayExempt(dir string) bool {
	name := filepath.Base(dir)
	if name == "archive" || name == paths.HomeRepo || plans.IsRepoFolder(name) {
		return true
	}
	ents, _ := os.ReadDir(dir) // an unreadable or absent folder holds nothing
	return slices.ContainsFunc(ents, func(e os.DirEntry) bool {
		return e.Type().IsRegular() && undatedNameRe().MatchString(e.Name())
	})
}

// strayBash rewrites a command creating plans under other plans/<x>/ folders to dated paths, else notes it.
func strayBash(in *core.Input) (core.Result, bool) {
	if in.CanonicalTool() != "Bash" {
		return core.Result{}, false
	}
	cmd := in.ToolCommand()
	var moves [][2]string
	for _, abs := range core.WrittenPathsPrecise(cmd, in.CWD) {
		if _, err := os.Stat(abs); err == nil || !isMarkdownPath(abs) {
			continue
		}
		taken := make([]string, len(moves))
		for i, m := range moves {
			taken[i] = m[1]
		}
		if slices.ContainsFunc(moves, func(m [2]string) bool { return m[0] == abs }) {
			continue // the same target written twice is moved once
		}
		if dest, ok, err := strayFolderDest(in, abs, taken...); ok && err == nil {
			moves = append(moves, [2]string{abs, dest})
		}
	}
	if len(moves) == 0 {
		return core.Result{}, false
	}
	return rewriteBashPaths(in, cmd, moves), true
}

// rewriteBashPaths moves each misplaced target to the dated path behind a mkdir of its folder, else notes it.
func rewriteBashPaths(in *core.Input, cmd string, moves [][2]string) core.Result {
	updated := in.CloneToolInput()
	out, msgs, made := cmd, []string{}, []string{}
	for _, m := range moves {
		next := ""
		if in.Agent() == core.AgentClaude && updated != nil {
			if sp := spelling(cmd, m[0]); strings.Count(cmd, sp) == 1 { // a later read of the old path would break
				next = replacePath(out, sp, m[1])
			}
		}
		if next == "" || next == out { // not rewritable (other agent, or the path sits in a heredoc body or no whole word)
			var notes []string
			for _, n := range moves {
				notes = append(notes, assets.HookPlanPathRedirect(n[0], textutil.QuoteSH(n[1])))
			}
			note := strings.Join(notes, "\n")
			return core.Result{SystemMessage: note, Context: note}
		}
		out = next
		msgs = append(msgs, assets.HookPlanPathMoved(m[0], m[1]))
		if newDir := filepath.Dir(m[1]); !slices.Contains(made, newDir) {
			made = append(made, newDir)
		}
	}
	out = rewriteMkdirs(out, cmd, moves)
	for _, d := range made {
		out = "mkdir -p " + textutil.QuoteSH(d) + " && " + out
	}
	updated["command"] = out
	msg := strings.Join(msgs, "\n")
	return core.Result{UpdatedInput: updated, SystemMessage: msg, Context: msg}
}

// rewriteMkdirs redirects each old folder's mkdir, unless a cd/ls/path still names it (that command would fail).
func rewriteMkdirs(out, cmd string, moves [][2]string) string {
	for _, m := range moves {
		old := spelling(cmd, filepath.Dir(m[0]))
		newDir := filepath.Dir(m[1])
		next := rewriteMkdir(out, old, newDir)
		if old != "" && !namesDir(strings.ReplaceAll(next, textutil.QuoteSH(newDir), " "), old) {
			out = next
		}
	}
	return out
}

// namesDir is true when s still has dir as a whole path word or the head of a longer path (`dir/x`), not `dirs`.
func namesDir(s, dir string) bool {
	unquote := strings.NewReplacer("\\", "", "'", "", "\"", "")
	s, dir = unquote.Replace(s), unquote.Replace(dir)
	if dir == "" {
		return false
	}
	for from := 0; ; {
		i := strings.Index(s[from:], dir)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(dir)
		startOK := i == 0 || strings.ContainsRune(" \t\n;|&<>(='\"", rune(s[i-1]))
		if startOK && (pathWordAt(s, i, end) || (end < len(s) && s[end] == '/')) {
			return true
		}
		from = i + 1
	}
}

// rewriteMkdir points a mkdir of the old stray folder at newDir so it is not recreated; ls/rm/cd of it stay as typed.
func rewriteMkdir(cmd, old, newDir string) string {
	var (
		b       strings.Builder
		pending []heredoc
		q       byte // 0, '\'' or '"'
	)
	quoted := textutil.QuoteSH(newDir)
	for i := 0; i < len(cmd); {
		n, nq, plain := plainStep(cmd, i, q)
		switch {
		case q == 0 && cmd[i] == '\n' && len(pending) > 0:
			end := skipHeredocBodies(cmd, i+1, pending)
			b.WriteString(cmd[i:end])
			i, pending = end, nil
		case plain:
			b.WriteString(cmd[i : i+n])
			i, q = i+n, nq
		case q == 0 && heredocOp(cmd, i):
			h, j := heredocAt(cmd, i)
			pending = append(pending, h)
			b.WriteString(cmd[i:j])
			i = j
		case q == 0:
			if pre, ok := mkdirOf(cmd, i, old); ok {
				b.WriteString("mkdir -p " + quoted) // -p so the prepended mkdir -p of newDir cannot make this one fail
				i += len(pre) + len(old)
				continue
			}
			b.WriteByte(cmd[i])
			i++
		default:
			b.WriteByte(cmd[i])
			i++
		}
	}
	return b.String()
}

// mkdirOf is the "mkdir -p " or "mkdir " prefix at cmd[i:] when old follows it as a whole word.
func mkdirOf(cmd string, i int, old string) (string, bool) {
	for _, pre := range []string{"mkdir -p ", "mkdir "} {
		rest := cmd[i:]
		if !strings.HasPrefix(rest, pre+old) {
			continue
		}
		if end := len(pre) + len(old); end == len(rest) || rest[end] == ' ' || rest[end] == '\n' {
			return pre, true
		}
	}
	return "", false
}

// heredoc is one pending here-document: its delimiter, and whether <<- lets tabs precede the closing line.
type heredoc struct {
	delim string
	tabs  bool
}

// replacePath swaps each shell-word-bounded spelled in cmd for dest when it is a redirect or mkdir/mv/cp/tee operand.
func replacePath(cmd, spelled, dest string) string {
	at := shell.QuoteAt(cmd)
	var (
		b       strings.Builder
		pending []heredoc
		q       byte // 0, '\'' or '"'
	)
	for i := 0; i < len(cmd); {
		n, nq, plain := plainStep(cmd, i, q)
		switch {
		case q == 0 && cmd[i] == '\n' && len(pending) > 0:
			end := skipHeredocBodies(cmd, i+1, pending)
			b.WriteString(cmd[i:end])
			i, pending = end, nil
		case plain:
			b.WriteString(cmd[i : i+n])
			i, q = i+n, nq
		case q == 0 && heredocOp(cmd, i):
			h, j := heredocAt(cmd, i)
			pending = append(pending, h)
			b.WriteString(cmd[i:j])
			i = j
		case operandAt(cmd, at, i, spelled, q):
			b.WriteString(spellFor(dest, q))
			i += len(spelled)
		default:
			b.WriteByte(cmd[i])
			i++
		}
	}
	return b.String()
}

// operandAt is true when spelled at cmd[i:] is a whole path word that is a redirect or mkdir/mv/cp/tee operand.
func operandAt(cmd string, at []byte, i int, spelled string, q byte) bool {
	if !strings.HasPrefix(cmd[i:], spelled) || !pathWordAt(cmd, i, i+len(spelled)) {
		return false
	}
	seg := strings.TrimRight(cmd[segStart(cmd, at, i):i], " \t")
	if q != 0 {
		seg = strings.TrimRight(strings.TrimSuffix(seg, string(q)), " \t")
	}
	return strings.HasSuffix(seg, ">") || strings.HasSuffix(seg, ">|") || writerCmd(shell.Tokens(seg))
}

// segStart is the index after the last unquoted command separator before cmd[i]; `>|` is a redirect, not a pipe.
func segStart(cmd string, at []byte, i int) int {
	for j := i - 1; j >= 0; j-- {
		if at[j] == 0 && strings.IndexByte(";|&\n", cmd[j]) >= 0 && (cmd[j] != '|' || j == 0 || cmd[j-1] != '>') {
			return j + 1
		}
	}
	return 0
}

// writerCmd is true when words, minus leading VAR=value words, run mkdir, mv, cp or tee.
func writerCmd(words []string) bool {
	for len(words) > 0 && strings.Contains(words[0], "=") {
		words = words[1:]
	}
	return len(words) > 0 && slices.Contains([]string{"mkdir", "mv", "cp", "tee"}, filepath.Base(words[0]))
}

// plainStep is the n bytes at cmd[i:] that pass through (an escape or quote mark) and the quote state after.
func plainStep(cmd string, i int, q byte) (n int, nq byte, ok bool) {
	c := cmd[i]
	switch {
	case c == '\\' && q != '\'' && i+1 < len(cmd):
		return 2, q, true
	case q != 0 && c == q:
		return 1, 0, true
	case q == 0 && (c == '\'' || c == '"'):
		return 1, c, true
	}
	return 0, q, false
}

// skipHeredocBodies is the index after the bodies of pending, which start at i, each ending at its delimiter line.
func skipHeredocBodies(cmd string, i int, pending []heredoc) int {
	for _, h := range pending {
		for i < len(cmd) {
			line, next := cmd[i:], len(cmd)
			if end := strings.IndexByte(cmd[i:], '\n'); end >= 0 {
				line, next = cmd[i:i+end], i+end+1
			}
			i = next
			if h.tabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == h.delim {
				break
			}
		}
	}
	return i
}

// heredocAt parses the << operator at cmd[i:], returning the here-document and the index after its delimiter word.
func heredocAt(cmd string, i int) (h heredoc, end int) {
	j := i + 2
	if j < len(cmd) && cmd[j] == '-' {
		h.tabs = true
		j++
	}
	for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
		j++
	}
	h.delim, end = delimWord(cmd, j)
	return h, end
}

// delimWord is the here-document delimiter starting at cmd[j:] with its quotes and escapes removed, and where it ends.
func delimWord(cmd string, j int) (string, int) {
	var word strings.Builder
	var wq byte
	for ; j < len(cmd); j++ {
		if wq == 0 && strings.ContainsRune(" \t\n;|&<>()", rune(cmd[j])) {
			break
		}
		n, nq, plain := plainStep(cmd, j, wq)
		if !plain {
			word.WriteByte(cmd[j])
			continue
		}
		if n == 2 { // an escaped character is kept without its backslash
			word.WriteByte(cmd[j+1])
		}
		j, wq = j+n-1, nq
	}
	return word.String(), j
}

// heredocOp is true when cmd[i:] opens a here-document, not a here-string or an arithmetic shift.
func heredocOp(cmd string, i int) bool {
	return strings.HasPrefix(cmd[i:], "<<") && !strings.HasPrefix(cmd[i:], "<<<") && !inArith(cmd[:i])
}

// inArith is true when an unclosed $(( opens in before, so a << after it is a shift, not a heredoc.
func inArith(before string) bool {
	return strings.LastIndex(before, "$((") > strings.LastIndex(before, "))")
}

// pathWordAt is true when cmd[i:end] is a whole path word, not a piece of a longer path.
func pathWordAt(cmd string, i, end int) bool {
	if i > 0 && !strings.ContainsRune(" \t\n;|&<>(='\"", rune(cmd[i-1])) {
		return false
	}
	return end >= len(cmd) || strings.ContainsRune(" \t\n;|&<>)}`'\"", rune(cmd[end]))
}

// spellFor is dest as written inside quote q (0 = unquoted, shell-quoted as needed).
func spellFor(dest string, q byte) string {
	switch q {
	case '\'':
		return strings.ReplaceAll(dest, "'", `'\''`)
	case '"':
		return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(dest)
	}
	return textutil.QuoteSH(dest)
}

// spelling is p as cmd writes it: absolute, else the ~/ form when only that appears.
func spelling(cmd, p string) string {
	if h, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, h+string(filepath.Separator)) && !strings.Contains(cmd, p) {
		return "~" + p[len(h):]
	}
	return p
}

// freeDated is the first absent datedNames candidate not in taken; a stat failure is returned.
func freeDated(prefix string, taken ...string) (string, error) {
	for cand := range datedNames(prefix) {
		if slices.Contains(taken, cand) {
			continue
		}
		_, err := os.Stat(cand)
		if os.IsNotExist(err) {
			return cand, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("no free name under %s", filepath.Dir(prefix))
}

// hasNameToken is true when a file name has one of words as a whole word ("my-plan.md", not "explanation.md").
func hasNameToken(base string, words ...string) bool {
	name := strings.TrimSuffix(strings.ToLower(base), filepath.Ext(base))
	for _, w := range strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if slices.Contains(words, w) {
			return true
		}
	}
	return false
}

// firstDraftWrite reports whether path is an undated draft not yet on disk; a later write was already checked.
func firstDraftWrite(path string) bool {
	if !isUndatedDraft(path) {
		return false
	}
	_, err := os.Stat(path)
	return err != nil
}

// missingTemplate lists the labels of the template headings content lacks, in template order.
func missingTemplate(content string) []string {
	headings := planHeadings([]byte(content))
	var out []string
	for _, want := range planTemplateHeadings {
		if !hasPlanHeading(headings, want) {
			out = append(out, want.label)
		}
	}
	return out
}

// gateDraft blocks the first write of content to an undated draft missing plan-template headings, naming them all.
func gateDraft(path, content string, stderr io.Writer) int {
	if !firstDraftWrite(path) {
		return core.ExitProceed
	}
	missing := missingTemplate(content)
	if len(missing) == 0 {
		return core.ExitProceed
	}
	tpl := plans.TemplatePath(paths.ConfigDir())
	if !paths.IsFile(tpl) {
		tpl = ""
	}
	_, _ = io.WriteString(stderr, assets.HookPlanTemplateBlock(filepath.Base(path), quoteJoin(missing, ", "), tpl,
		strings.Join(PlanTemplateHeadings(), "\n")+"\n"))
	return core.ExitBlock
}

// quoteJoin joins labels, each Go-quoted, with sep.
func quoteJoin(labels []string, sep string) string {
	out := make([]string, len(labels))
	for i, l := range labels {
		out[i] = strconv.Quote(l)
	}
	return strings.Join(out, sep)
}

// fixDraft adds a missing "# Plan:" prefix to a top-of-file H1 and a missing ## Tasks list when those are all it lacks.
func fixDraft(content string) (fixed string, added []string, ok bool) {
	missing := missingTemplate(content)
	fixed = content
	for _, label := range missing {
		switch label {
		case "# Plan:":
			rest := strings.TrimLeft(fixed, "\r\n")
			if !strings.HasPrefix(rest, "# ") {
				return "", nil, false
			}
			fixed = fixed[:len(fixed)-len(rest)] + "# Plan: " + rest[len("# "):]
		case "## Tasks":
			fixed = string(withTasks([]byte(fixed)))
		default:
			return "", nil, false
		}
	}
	if len(missing) == 0 || len(missingTemplate(fixed)) != 0 {
		return "", nil, false
	}
	return fixed, missing, true
}

// fixPlanDraft rewrites a Claude first draft write whose only gaps fixDraft fills; ok is false otherwise.
func fixPlanDraft(in *core.Input) (core.Result, bool) {
	if tool := strings.ToLower(in.ToolName); in.Agent() != core.AgentClaude || tool != "" && tool != "write" && tool != "create" {
		return core.Result{}, false
	}
	path := paths.AnchorPath(in.Nested("tool_input", "file_path"), in.CWD)
	if !firstDraftWrite(path) {
		return core.Result{}, false
	}
	fixed, added, ok := fixDraft(in.Nested("tool_input", "content"))
	updated := in.CloneToolInput()
	if !ok || updated == nil {
		return core.Result{}, false
	}
	updated["content"] = fixed
	note := fmt.Sprintf("plan-template: added %s to %s", quoteJoin(added, " and "), filepath.Base(path))
	return core.Result{UpdatedInput: updated, SystemMessage: note}, true
}

// hookLockWait bounds how long a hook waits on a held lock; paths.WithFileLock's 2 minutes would stall the tool call.
var hookLockWait = time.Second

// Mirror (PostToolUse Write|Edit) copies each undated-draft write to its dated file; the first dest is recorded.
func Mirror(in *core.Input, stderr io.Writer) int {
	_, code := mirror(in, stderr)
	return code
}

// MirrorResult is Mirror as a hook Result: a moved draft's new path reaches the model as additionalContext.
func MirrorResult(in *core.Input) core.Result {
	var b bytes.Buffer
	note, code := mirror(in, &b)
	res := core.ExitResult(code, b.String())
	res.Context = note
	return res
}

func mirror(in *core.Input, stderr io.Writer) (note string, code int) {
	if p := paths.AnchorPath(in.Nested("tool_input", "file_path"), in.CWD); isMarkdownPath(p) && paths.InsideDir(p, plansRoot()) {
		plans.RecordBorn(p) // a dated plan written by the tool itself; drafts get theirs in writePlan
	}
	path, content, ok := mirrorSource(in)
	if !ok {
		return note, core.ExitProceed
	}
	if in.PermissionMode != "" && in.PermissionMode != "plan" { // plan mode keeps editing the draft until approval
		var err error
		if note, err = fileRootDraft(in, path, content, stderr); err != nil {
			fmt.Fprintf(stderr, "plan-mirror: %v\n", err)
		}
		return note, core.ExitProceed
	}
	err := paths.WithFileLockWithin(filepath.Join(paths.StateDir(), "plan-mirror"), hookLockWait, func() error {
		return writeMirroredDraft(in, path, content)
	})
	if err != nil {
		fmt.Fprintf(stderr, "plan-mirror: %v\n", err)
	}
	return note, core.ExitProceed
}

func writeMirroredDraft(in *core.Input, path string, content []byte) error {
	base := filepath.Base(path)
	dest, ok := plans.ReadRecordedDest(base)
	if !ok {
		dest, _ = planDestination(in, planTitle(content), content, false)
		if err := plans.RecordDest(base, dest); err != nil {
			dropEmptyClaim(dest)
			return err
		}
	}
	if cur, rerr := os.ReadFile(dest); rerr == nil && bytes.Equal(cur, content) {
		return nil
	}
	err := os.MkdirAll(filepath.Dir(dest), 0o700)
	if err == nil {
		err = plans.WriteFile(dest, content)
	}
	if err != nil {
		dropEmptyClaim(dest)
	}
	return err
}

// mirrorSource returns the undated draft a Write/Edit touched and its non-blank content.
func mirrorSource(in *core.Input) (path string, content []byte, ok bool) {
	tool := strings.ToLower(in.ToolName)
	if tool != "" && tool != "write" && tool != "edit" && tool != "create" {
		return "", nil, false
	}
	if path, ok = draftTarget(in); !ok {
		return "", nil, false
	}
	content, err := os.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(content)) == 0 {
		return "", nil, false
	}
	return path, content, true
}
