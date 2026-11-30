// Restriction policy — R40: an edit that adds a deny, ask or block entry, or a new blocking path, is denied for all.

package safety

import (
	"context"
	"encoding/json"
	"fmt"
	"go/scanner"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/paths"
)

const restrictReason = "R40: adding a restriction is auto-denied"

const patchBegin = "*** Begin Patch"

// change is one file's text before and after a call: whole files, or the edit's fragments when it cannot be applied.
type change struct{ path, before, after string }

type policyKind int

const (
	notPolicy policyKind = iota
	policyJSON
	policyGo
)

// policyJSONFiles are the repo-relative policy files besides any settings.json; gate-rules.json carries decisions.
var policyJSONFiles = []string{"internal/assets/settings/template.json", "internal/assets/shell/guards.json",
	"internal/assets/shell/gate-rules.json", "internal/assets/settings/automode.json"}

// blockingGoDirs hold hook and gate code whose new block paths count as restrictions (non-test .go files).
var blockingGoDirs = []string{"/internal/hooks/", "/internal/dev/worktree/", "/internal/agent/",
	"/internal/platform/settings/", "/internal/platform/permission/"}

// restrictLists are the JSON keys whose list members, and the decision values, that restrict.
var restrictLists = map[string]bool{"deny": true, "ask": true, "block": true, "soft_deny": true, "hard_deny": true}

func kindOf(p string) policyKind {
	p = filepath.ToSlash(p)
	if base := filepath.Base(p); base == "settings.json" || base == "settings.local.json" {
		return policyJSON
	}
	if slices.ContainsFunc(policyJSONFiles, func(f string) bool { return strings.HasSuffix(p, "/"+f) }) {
		return policyJSON
	}
	if strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") &&
		slices.ContainsFunc(blockingGoDirs, func(d string) bool { return strings.Contains(p, d) }) {
		return policyGo
	}
	return notPolicy
}

// restrictionVerdict denies a call that adds a restriction, in the main session and in every agent alike.
func restrictionVerdict(in *core.Input) core.Result {
	if p := splicedPolicyPath(in); p != "" {
		return core.Result{Decision: core.Block, Floor: true, Rule: "restriction added",
			Reason: "R40: edit hook/permission code with the Edit tool so the restriction check can read it (" + p + ")"}
	}
	for _, c := range policyChanges(in) {
		if what := addedRestriction(c); what != "" {
			return core.Result{Decision: core.Block, Floor: true, Rule: "restriction added",
				Reason: fmt.Sprintf("%s (%s: %s)", restrictReason, c.path, what)}
		}
	}
	return core.Result{}
}

// splicedPolicyPath is a hook, permission or deny-list file a Bash command writes (its text cannot be read pre-run).
func splicedPolicyPath(in *core.Input) string {
	if !strings.EqualFold(in.CanonicalTool(), "Bash") || strings.Contains(in.ToolCommand(), patchBegin) {
		return ""
	}
	for _, p := range core.WrittenPathsPrecise(in.ToolCommand(), in.CWD) {
		if b := filepath.Base(p); kindOf(p) != notPolicy && b != "settings.json" && b != "settings.local.json" {
			return p
		}
	}
	return ""
}

// policyChanges are the policy-file changes a call makes: an apply_patch body (Bash or tool) or a Write/Edit call.
func policyChanges(in *core.Input) []change {
	if strings.EqualFold(in.CanonicalTool(), "Bash") {
		if cmd := in.ToolCommand(); strings.Contains(cmd, patchBegin) {
			return patchChanges(cmd, in.CWD)
		}
		return nil
	}
	ti := in.ToolInput()
	for _, v := range ti {
		if s, _ := v.(string); strings.Contains(s, patchBegin) {
			return patchChanges(s, in.CWD)
		}
	}
	path := core.ToolPath(ti)
	if path == "" || kindOf(path) == notPolicy {
		return nil
	}
	return toolChanges(paths.AnchorPath(path, in.CWD), ti)
}

// toolChanges applies a Write body or Edit/MultiEdit replacements to the file on disk.
func toolChanges(path string, ti map[string]any) []change {
	b, _ := os.ReadFile(path)
	disk := string(b)
	if s, ok := ti["content"].(string); ok {
		return []change{{path, disk, s}}
	}
	after, out := disk, []change(nil)
	pairs, _ := ti["edits"].([]any)
	for _, p := range append(pairs, ti) {
		m, _ := p.(map[string]any)
		old, repl := strField(m, "old_string", "oldString"), strField(m, "new_string", "newString")
		if old == "" && repl == "" {
			continue
		}
		if old == "" || !strings.Contains(after, old) {
			out = append(out, change{path, old, repl})
			continue
		}
		n := 1
		if all, _ := m["replace_all"].(bool); all {
			n = -1
		}
		after = strings.Replace(after, old, repl, n)
	}
	if after != disk {
		out = append(out, change{path, disk, after})
	}
	return out
}

// patchChanges applies each policy file's apply_patch hunks to disk; an unmatched hunk is judged as its fragments.
func patchChanges(raw, cwd string) []change {
	var out []change
	var path string
	var hunks [][2][]string
	flush := func() {
		if path != "" {
			out = append(out, applyHunks(path, hunks)...)
		}
		path, hunks = "", nil
	}
	for line := range strings.SplitSeq(raw, "\n") {
		if p, ok := patchFile(line); ok {
			flush()
			if kindOf(p) != notPolicy {
				path, hunks = paths.AnchorPath(p, cwd), [][2][]string{{}}
			}
			continue
		}
		if path == "" || line == "" || strings.HasPrefix(line, "*** ") {
			continue
		}
		if strings.HasPrefix(line, "@@") {
			hunks = append(hunks, [2][]string{})
			continue
		}
		hunkLine(&hunks[len(hunks)-1], line)
	}
	flush()
	return out
}

// hunkLine adds a context, removed or added patch line to hunk h's old and new sides.
func hunkLine(h *[2][]string, line string) {
	switch line[0] {
	case ' ':
		h[0], h[1] = append(h[0], line[1:]), append(h[1], line[1:])
	case '-':
		h[0] = append(h[0], line[1:])
	case '+':
		h[1] = append(h[1], line[1:])
	}
}

// patchFile is the path an Add or Update header names; a delete removes restrictions and is never judged.
func patchFile(line string) (string, bool) {
	for _, h := range []string{"*** Add File:", "*** Update File:", "*** Delete File:", "*** Move to:"} {
		if p, ok := strings.CutPrefix(line, h); ok {
			if h == "*** Delete File:" {
				return "", true
			}
			return strings.TrimSpace(p), true
		}
	}
	return "", false
}

func applyHunks(path string, hunks [][2][]string) []change {
	b, _ := os.ReadFile(path)
	disk := string(b)
	after, out := disk, []change(nil)
	for _, h := range hunks {
		old, repl := strings.Join(h[0], "\n"), strings.Join(h[1], "\n")
		switch {
		case old == repl:
		case old == "" && after == "":
			after = repl // an added file
		case old != "" && strings.Contains(after, old):
			after = strings.Replace(after, old, repl, 1)
		default:
			out = append(out, change{path, old, repl})
		}
	}
	if after != disk {
		out = append(out, change{path, disk, after})
	}
	return out
}

// addedRestriction names the first restriction c adds ("" when none); JSON that does not parse is not judged.
func addedRestriction(c change) string {
	if kindOf(c.path) == policyGo {
		return goAdded(c.path, c.before, c.after)
	}
	var o, n any
	if c.before != "" && json.Unmarshal([]byte(c.before), &o) != nil {
		return ""
	}
	if json.Unmarshal([]byte(c.after), &n) != nil {
		return ""
	}
	return jsonAdded("", o, n)
}

// jsonAdded walks objects: a new deny/ask/block member, a newly set disable* key, or a new deny/ask/block decision.
func jsonAdded(at string, o, n any) string {
	nm, ok := n.(map[string]any)
	if !ok {
		return ""
	}
	om, _ := o.(map[string]any)
	keys := make([]string, 0, len(nm))
	for k := range nm {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		p := strings.TrimPrefix(at+"."+k, ".")
		if s := keyAdded(k, p, om[k], nm[k]); s != "" {
			return s
		}
	}
	return ""
}

// keyAdded judges one key's old and new values at path p, then recurses into an object value.
func keyAdded(k, p string, ov, nv any) string {
	if restrictLists[k] {
		if m := newMember(ov, nv, func(any) bool { return true }); m != "" {
			return p + " + " + m
		}
	}
	if strings.HasPrefix(k, "disable") && truthy(nv) && !reflect.DeepEqual(ov, nv) {
		return p + " set"
	}
	if m := newMember(ov, nv, restrictiveDecision); m != "" {
		return p + " + " + m
	}
	return jsonAdded(p, ov, nv)
}

// newMember is the first member of list nv that pick selects and list ov lacks, as JSON ("" when none).
func newMember(ov, nv any, pick func(any) bool) string {
	nl, ok := nv.([]any)
	if !ok {
		return ""
	}
	ol, _ := ov.([]any)
	for _, v := range nl {
		if pick(v) && !slices.ContainsFunc(ol, func(x any) bool { return reflect.DeepEqual(x, v) }) {
			b, _ := json.Marshal(v)
			return string(b)
		}
	}
	return ""
}

func restrictiveDecision(v any) bool {
	m, _ := v.(map[string]any)
	d, _ := m["decision"].(string)
	return restrictLists[d]
}

func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	}
	return false
}

// blockMarkers are the code forms of a blocking path; a marker whose count grows means the edit adds blocking.
var blockMarkers = sync.OnceValue(func() []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range []string{
		`\bcore\.Block\b`, `\bDecision:\s*Block\b`, `"(?:permissionDecision|decision)"\s*:\s*"deny"`,
		`\bExit\(2\)|\bexit 2\b`,
		"(?im)^\\s*return\\b[^\\n]*(?:errors\\.New|Errorf)\\(\\s*[\"`][^\"`\\n]*\\brefus(?:e|ed|es|al|als|ing)\\b",
		"(?im)^\\s*return\\b[^\\n]*(?:errors\\.New|Errorf)\\(\\s*[\"`][^\"`\\n]*\\b(?:blocked|denied|not allowed)", `\bBlocks:\s*true\b`,
	} {
		out = append(out, regexp.MustCompile(p))
	}
	return out
})

// goAdded names the first block marker the Go code (comments blanked) gains; a move keeps every count.
func goAdded(path, before, after string) string {
	ob, nb := goCode(before+"\n"+branchRemoved(path)), goCode(after)
	for _, re := range blockMarkers() {
		if len(re.FindAllStringIndex(nb, -1)) > len(re.FindAllStringIndex(ob, -1)) {
			return "adds a blocking path (" + re.String() + ")"
		}
	}
	return ""
}

// goCode is src with every comment blanked, so a comment-only change counts no marker; fragments scan too.
func goCode(src string) string {
	b := []byte(src)
	f := token.NewFileSet().AddFile("", -1, len(b))
	var s scanner.Scanner
	s.Init(f, b, nil, scanner.ScanComments)
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok != token.COMMENT {
			continue
		}
		for i := f.Offset(pos); i < len(b) && i < f.Offset(pos)+len(lit); i++ {
			if b[i] != '\n' {
				b[i] = ' '
			}
		}
	}
	return string(b)
}

// branchRemoved is the lines the branch removed from path since the merge-base; restoring them adds nothing.
func branchRemoved(path string) string {
	ctx := context.Background()
	dir := filepath.Dir(path)
	base, err := exec.CommandContext(ctx, "git", "-C", dir, "merge-base", "HEAD", "main").Output()
	if err != nil {
		return ""
	}
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "diff", "-U0", strings.TrimSpace(string(base))+"..HEAD", "--", filepath.Base(path)).Output()
	if err != nil {
		return ""
	}
	var rm []string
	for l := range strings.SplitSeq(string(out), "\n") {
		if strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "---") {
			rm = append(rm, l[1:])
		}
	}
	return strings.Join(rm, "\n")
}
