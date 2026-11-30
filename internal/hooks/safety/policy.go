package safety

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/permission"
	"github.com/edotau/claude-code/internal/platform/settings"
	"github.com/edotau/claude-code/internal/platform/shell"
)

// policy is the settings.json permissions.deny safety-scan reads: Bash rules, Edit/Write globs, other tools' rules.
type policy struct {
	bashDeny []permission.Rule
	editDeny []string
	pathDeny []pathRule        // Read, Grep and Glob rows, raw globs
	toolDeny []permission.Rule // every other tool: WebFetch, WebSearch, MCP…
	edit     policyGlobs
	read     map[string]policyGlobs
	tools    map[string][]permission.Rule
	twin     map[string]string // raw absolute glob -> its folded symlink-resolved glob, when that differs
}

// pathRule is a Read, Grep or Glob row with its raw glob (ParseRule's ~ expansion loses the anchor).
type pathRule struct{ tool, glob string }

// rowGlob is the raw argument of a parsed tool row; a bare tool row covers every path.
func rowGlob(row string, r permission.Rule) string {
	row = strings.TrimSpace(row)
	if r.Arg == "" {
		return "**/*"
	}
	return strings.TrimSpace(row[strings.IndexByte(row, '(')+1 : len(row)-1])
}

var (
	policyCache  = paths.NewStampCache[livePol]("safety.policy")
	templateDeny = sync.OnceValue(func() []string {
		var doc struct {
			Permissions settings.PermissionLists `json:"permissions"`
		}
		_ = json.Unmarshal(settings.Template(), &doc) // the embedded template is tested
		return doc.Permissions.Deny
	})
)

var templateCache = struct {
	sync.Mutex
	key   string
	value policy
}{}

// templatePolicy recompiles if the home or config anchor changes, without mutating any previously loaded policy.
func templatePolicy() policy {
	home, _ := os.UserHomeDir()
	key := home + "\x00" + paths.ConfigDir()
	templateCache.Lock()
	defer templateCache.Unlock()
	if templateCache.key != key {
		templateCache.value = parsePolicy(templateDeny())
		templateCache.key = key
	}
	return templateCache.value
}

// livePol is the cached settings policy: rows at once, symlink twins and globs on first use of full.
type livePol struct {
	bashDeny []permission.Rule
	editDeny []string
	full     func() policy
}

func lazyPolicy(rows policy) livePol {
	return livePol{bashDeny: rows.bashDeny, editDeny: rows.editDeny,
		full: sync.OnceValue(func() policy { return compiled(rows) })}
}

// livePolicy is the user settings policy; a missing or broken settings.json falls back to the template's.
func livePolicy() livePol {
	p, err := policyCache.Get(settings.SettingsFile(), readPolicy)
	if err != nil {
		noteFallback(err)
		t := templatePolicy()
		return livePol{bashDeny: t.bashDeny, editDeny: t.editDeny, full: func() policy { return t }}
	}
	return p
}

// readPolicy is settings.LivePermissions with a stat-sized buffer: on a 5 KB file 38 to 31 allocs, 13.7 to 8.4 KB.
func readPolicy() (p livePol, err error) {
	const maxBytes = 4 << 20
	f, err := os.Open(settings.SettingsFile())
	if err != nil {
		return p, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return p, err
	}
	// ReadFrom needs spare capacity to probe EOF without growing a correctly sized buffer.
	buf := bytes.NewBuffer(make([]byte, 0, min(info.Size(), maxBytes)+bytes.MinRead+1))
	if _, err := buf.ReadFrom(io.LimitReader(f, maxBytes+1)); err != nil {
		return p, err
	}
	if buf.Len() > maxBytes {
		return p, fmt.Errorf("%w (%s): trim it below 4 MiB or safety-scan keeps using template permissions",
			settings.ErrTooLarge, filepath.Base(settings.SettingsFile()))
	}
	var doc struct {
		Permissions *struct {
			Allow       []string  `json:"allow"` // allow and ask are decoded only so a malformed list rejects the file
			Ask         []string  `json:"ask"`
			Deny        *[]string `json:"deny"`
			DefaultMode string    `json:"defaultMode"` // decoded only so the error text matches settings.LivePermissions
		} `json:"permissions"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		return p, fmt.Errorf("settings.json: %w", err)
	}
	if doc.Permissions == nil || doc.Permissions.Deny == nil {
		return p, errNoDeny
	}
	return lazyPolicy(parseRows(*doc.Permissions.Deny)), nil
}

var fallbackOnce sync.Once

// errNoDeny is a settings.json that leaves permissions to the template, as every launch's merge fills them in.
var errNoDeny = errors.New("settings.json: permissions.deny is missing")

// noteFallback says once per process why the template permissions apply; a missing file is a normal install.
func noteFallback(err error) {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNoDeny) {
		return
	}
	fallbackOnce.Do(func() {
		cause := "settings.json unreadable or invalid (" + err.Error() + ")"
		if errors.Is(err, settings.ErrTooLarge) {
			cause = "settings.json over 4 MiB"
		}
		fmt.Fprintln(os.Stderr, "safety-scan: "+cause+": using template permissions; custom deny rows not applied")
	})
}

// parsePolicy keeps Bash rules, Edit/Write path args and other tools' rules; an unparseable rule is skipped.
func parsePolicy(deny []string) policy { return compiled(parseRows(deny)) }

// compiled adds the symlink twins and compiled globs a Bash call rarely needs.
func compiled(p policy) policy {
	p.twin = canonTwins(p)
	p.compileGlobs()
	return p
}

func parseRows(deny []string) policy {
	var p policy
	for _, s := range deny {
		r, err := permission.ParseRule(s)
		switch g := editGlob(s); {
		case err == nil && r.Tool == "Bash":
			p.bashDeny = append(p.bashDeny, r)
		case g != "":
			p.editDeny = append(p.editDeny, g)
		case err == nil && pathTools[r.Tool]:
			p.pathDeny = append(p.pathDeny, pathRule{r.Tool, rowGlob(s, r)})
		case err == nil:
			p.toolDeny = append(p.toolDeny, r)
		}
	}
	return p
}

// policyGlobs holds immutable fixed globs; relative paths still resolve symlinks on every use.
type policyGlobs struct {
	fixed, relative []string
}

func compilePolicyGlobs(raw []string, twin map[string]string) policyGlobs {
	var g policyGlobs
	for _, r := range raw {
		if a := anchorGlob(r, ""); a != "" {
			g.fixed = append(g.fixed, a)
			if c := twin[r]; c != "" && c != a {
				g.fixed = append(g.fixed, c)
			}
		} else {
			g.relative = append(g.relative, r)
		}
	}
	return g
}

func (g policyGlobs) at(cwd string) []string {
	if len(g.relative) == 0 || cwd == "" {
		return g.fixed
	}
	return append(foldedGlobs(g.relative, cwd, nil), g.fixed...)
}

func (p *policy) compileGlobs() {
	p.edit = compilePolicyGlobs(p.editDeny, p.twin)
	p.read = make(map[string]policyGlobs)
	p.tools = make(map[string][]permission.Rule)
	for tool := range pathTools {
		var raw []string
		for _, r := range p.pathDeny {
			if r.tool == tool {
				raw = append(raw, r.glob)
			}
		}
		p.read[tool] = compilePolicyGlobs(raw, p.twin)
	}
	for _, r := range p.toolDeny {
		p.tools[r.Tool] = append(p.tools[r.Tool], r)
	}
}

// canonTwins resolves each absolute path glob's symlinks once, at parse time.
func canonTwins(p policy) map[string]string {
	twin, dirs := map[string]string{}, map[string]string{}
	raw := slices.Clone(p.editDeny)
	for _, r := range p.pathDeny {
		raw = append(raw, r.glob)
	}
	for _, g := range raw {
		if a := anchorGlob(g, ""); filepath.IsAbs(a) {
			if c := canonGlob(a, dirs); c != a {
				twin[g] = c
			}
		}
	}
	return twin
}

// canonGlob is anchored glob a with its literal directory prefix resolved and escaped; wildcards stay wildcards.
func canonGlob(a string, dirs map[string]string) string {
	prefix, rest := a, ""
	if i := strings.IndexAny(a, "*?"); i >= 0 {
		j := strings.LastIndexByte(a[:i], '/')
		prefix, rest = a[:max(j, 0)], a[max(j, 0):]
	}
	if prefix == "" {
		return a
	}
	// CanonDeep(prefix); a non-link resolves via its parent, memoized in dirs, as deny globs share ancestors ($HOME)
	prefix = filepath.Clean(prefix)
	canon, dir := "", filepath.Dir(prefix)
	if fi, err := os.Lstat(prefix); dir == prefix || err == nil && fi.Mode()&os.ModeSymlink != 0 {
		canon = paths.CanonDeep(prefix)
	} else {
		if _, ok := dirs[dir]; !ok {
			dirs[dir] = paths.CanonDeep(dir)
		}
		canon = filepath.Join(dirs[dir], filepath.Base(prefix))
	}
	return paths.FoldCase(paths.CleanGlob(paths.EscapeGlob(canon) + rest))
}

// editGlob is the raw path glob of an Edit/Write row, else "" (raw arg: ParseRule's ~ expansion loses the anchor).
func editGlob(row string) string {
	if row == "Edit" || row == "Write" { // a bare tool row covers every path
		return "**/*"
	}
	for _, tool := range [...]string{"Edit(", "Write("} {
		g, ok := strings.CutPrefix(row, tool)
		if !ok || !strings.HasSuffix(g, ")") {
			continue
		}
		if g = strings.TrimSpace(strings.TrimSuffix(g, ")")); g != "" {
			return g
		}
	}
	return ""
}

// settingsRuleHit is the first of rules a segment of cmd runs (wrappers, sh -c, substitutions seen through), else "".
func settingsRuleHit(cmd, cwd string, rules []permission.Rule) string {
	judge := func(rs []permission.Rule) bool {
		return permission.Permissions{Mode: permission.PermAllow, Deny: rs}.DecideAt(cwd, "Bash", cmd) == permission.Deny
	}
	if len(rules) == 0 {
		return ""
	}
	if !judge(rules) {
		return rmRootHit(cmd, rules)
	}
	for _, r := range rules {
		if judge([]permission.Rule{r}) {
			return r.String()
		}
	}
	return "command nests too deep to check" // decideBash fails closed past depth 8
}

// rmRootHit is the first `rm -rf /` or `rm -rf ~` row a forced recursive rm in cmd matches, in any flag spelling.
func rmRootHit(cmd string, rules []permission.Rule) string {
	if !strings.Contains(cmd, "rm") {
		return ""
	}
	for _, r := range rules {
		forced, ops := rmArgs(shell.Tokens(r.Arg))
		if len(ops) != 1 || !forced || rootClass(ops[0]) == "" {
			continue
		}
		if rmRootIn(cmd, rootClass(ops[0]), 0) {
			return r.String()
		}
	}
	return ""
}

// rmRootIn reports a forced recursive rm of root class in cmd's segments, substitutions and `sh -c` bodies.
func rmRootIn(cmd, class string, depth int) bool {
	outer, subs := shell.ExtractSubstitutions(cmd)
	for _, s := range subs {
		if depth < 8 && rmRootIn(s, class, depth+1) {
			return true
		}
	}
	hit := false
	core.SegmentTargets(outer, "", func(rest []string) []string {
		forced, ops := rmArgs(permission.UnwrapXargs(unwrapAll(rest)))
		hit = hit || forced && slices.ContainsFunc(ops, func(o string) bool { return rootClass(o) == class })
		return nil
	})
	return hit
}

// rmArgs reads an rm call: forced is -r/-R and -f in any cluster or long form (GNU abbreviations too).
func rmArgs(toks []string) (forced bool, ops []string) {
	if len(toks) == 0 || filepath.Base(toks[0]) != "rm" {
		return false, nil
	}
	var rec, force, end bool
	for _, a := range toks[1:] {
		switch {
		case end || !strings.HasPrefix(a, "-"):
			ops = append(ops, a)
		case a == "--":
			end = true
		default:
			r, f := rmFlag(a)
			rec, force = rec || r, force || f
		}
	}
	return rec && force, ops
}

// rmFlag is what one rm option sets: a short cluster by letter, a long one by unambiguous prefix.
func rmFlag(a string) (rec, force bool) {
	if long, ok := strings.CutPrefix(a, "--"); ok {
		return long != "" && strings.HasPrefix("recursive", long), long != "" && strings.HasPrefix("force", long)
	}
	return strings.ContainsAny(a, "rR"), strings.Contains(a, "f")
}

// rootClass is "/" for `/` and `/*`, "~" for `~`, `~/`, $HOME, ${HOME} or the home path (unquoted words), else "".
func rootClass(t string) string {
	home, _ := os.UserHomeDir()
	for _, h := range []string{"${HOME}", "$HOME", home} {
		if h != "" && (t == h || t == h+"/") {
			return "~"
		}
	}
	switch t {
	case "/", "/*":
		return "/"
	case "~", "~/":
		return "~"
	}
	return ""
}

// sudoDenied reports a settings deny row aimed at sudo; read raw, since DecideAt unwraps sudo as a wrapper.
func sudoDenied() bool {
	return slices.ContainsFunc(livePolicy().bashDeny, func(r permission.Rule) bool {
		a := strings.TrimSpace(r.Arg)
		return r.Tool == "Bash" && (a == "sudo" || a == "sudo:*" || a == "sudo *")
	})
}

// anchorGlob resolves a user-settings path pattern: //abs, ~/home, /config-dir, **/anywhere, else cwd ("" if none).
func anchorGlob(g, cwd string) string {
	switch {
	case strings.HasPrefix(g, "//"):
		g = g[1:]
	case strings.HasPrefix(g, "~/"):
		g = paths.ExpandHome(g)
	case strings.HasPrefix(g, "/"):
		g = filepath.Join(paths.ConfigDir(), g)
	case strings.HasPrefix(g, "**/"):
	case cwd == "":
		return ""
	default:
		g = filepath.Join(cwd, strings.TrimPrefix(g, "./"))
	}
	return paths.FoldCase(paths.CleanGlob(g))
}

// foldedGlobs are raw globs anchored at cwd, case-folded, each beside its symlink-resolved form; unanchorable drop.
func foldedGlobs(raw []string, cwd string, twin map[string]string) []string {
	var out []string
	dirs := map[string]string{}
	for _, g := range raw {
		a, rel := anchorGlob(g, ""), false
		if a == "" {
			a, rel = anchorGlob(g, cwd), true
		}
		if a == "" {
			continue
		}
		out = append(out, a)
		c, ok := twin[g]
		if !ok && rel && filepath.IsAbs(a) { // cwd-relative: resolved per call
			c, ok = canonGlob(a, dirs), true
		}
		if ok && c != a {
			out = append(out, c)
		}
	}
	return out
}

// globNeedle is the longest wildcard-free run of an anchored glob, home-relative, that a script must mention.
func globNeedle(g, home string) string {
	var best string
	a := anchorGlob(g, "")
	if a == "" { // a cwd-relative glob has no anchor yet; its own text is the needle
		a = paths.FoldCase(paths.CleanGlob(strings.TrimPrefix(g, "./")))
	}
	for _, part := range strings.FieldsFunc(strings.TrimPrefix(a, paths.FoldCase(home)), func(r rune) bool {
		return r == '*' || r == '?'
	}) {
		if part = strings.TrimLeft(part, "/"); len(part) > len(best) {
			best = part
		}
	}
	if len(best) < 4 {
		return ""
	}
	return best
}
