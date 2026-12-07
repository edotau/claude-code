package bank

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Scope sources written outside frontmatter: the owner-reviewed backfill and a note created in a session.
const (
	SourceManual = "manual"
	SourceCWD    = "cwd"
)

// globalScope is the frontmatter `scope` value that keeps a note in every repo's recall.
const globalScope = "global"

// ScopeProposal is one repo the backfill would record for a Global note, and the name in it that matched.
type ScopeProposal struct {
	Scope memo.DocScope `json:"scope"`
	Name  string        `json:"name"`
	Alias string        `json:"alias"`
}

// Unscoped lists the notes with no repo or project row; every repo's recall and index show them as Global. A note whose
// frontmatter says `scope: global` is left out: it is Global on purpose and no backfill may scope it.
func (s *Store) Unscoped(ctx context.Context) ([]memo.IndexRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, name, description, type FROM docs d WHERE kind = 'note'
		AND NOT EXISTS(SELECT 1 FROM doc_scopes WHERE doc = d.path AND scope_kind IN ('repo','project'))
		ORDER BY path`)
	if err != nil {
		return nil, fmt.Errorf("bank: read unscoped notes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []memo.IndexRow
	for rows.Next() {
		var r memo.IndexRow
		var typ string
		if err := rows.Scan(&r.Path, &r.Name, &r.Description, &typ); err != nil {
			return nil, err
		}
		r.Type = memo.NoteType(typ)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(out, func(r memo.IndexRow) bool { return s.markedGlobal(r.Path) }), nil
}

// markedGlobal reports whether the note file's frontmatter says `scope: global`; an unreadable file is not.
func (s *Store) markedGlobal(rel string) bool {
	raw, err := os.ReadFile(filepath.Join(s.dir, rel))
	if err != nil {
		return false
	}
	fm, _, ok := textx.SplitFrontmatter(string(raw))
	if !ok {
		return false
	}
	f, _ := parseFrontmatter(fm)
	return strings.EqualFold(f.Scope, globalScope)
}

// RepoValues lists the distinct repo names recorded in doc_scopes.
func (s *Store) RepoValues(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT scope_val FROM doc_scopes WHERE scope_kind = 'repo' ORDER BY 1`)
	if err != nil {
		return nil, fmt.Errorf("bank: read repo scopes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// KnownNote reports whether rel is indexed, or its bytes match an indexed note so the file is a moved or copied one.
func (s *Store) KnownNote(ctx context.Context, rel string) (bool, error) {
	hash := ""
	if raw, err := os.ReadFile(filepath.Join(s.dir, rel)); err == nil {
		hash = fsx.SHA256Bytes(raw)
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM docs WHERE path = ? OR (hash = ? AND hash != '')`,
		filepath.ToSlash(rel), hash).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("bank: look up %s: %w", rel, err)
	}
	return n > 0, nil
}

// ScopeCreated gives a newly created note the session's repo, unless its frontmatter names a repo, a project or
// `scope: global`; it reports whether a row was written.
func (s *Store) ScopeCreated(ctx context.Context, rel, repo string) (bool, error) {
	if repo == "" {
		return false, nil
	}
	raw, err := os.ReadFile(filepath.Join(s.dir, rel))
	if err != nil {
		return false, err
	}
	info, err := os.Stat(filepath.Join(s.dir, rel))
	if err != nil {
		return false, err
	}
	n := parseNote(filepath.ToSlash(rel), raw, info)
	f := n.Frontmatter
	if n.kind != kindNote || f.Repo != "" || f.Project != "" || strings.EqualFold(f.Scope, globalScope) {
		return false, nil
	}
	sc := memo.DocScope{DocID: n.ID, Kind: memo.ScopeRepo, Value: repo, Source: SourceCWD}
	return true, s.SetScope(ctx, sc)
}

// ProposeScopes matches each Global note's path, name and description against the other repos' names; current and
// any repo whose name is part of it are skipped, so the harness's own notes stay Global.
func ProposeScopes(notes []memo.IndexRow, repos []string, current string) []ScopeProposal {
	aliases := repoAliases(repos, current)
	var out []ScopeProposal
	for _, n := range notes {
		text := strings.ToLower(n.Path + " " + n.Name + " " + n.Description)
		for _, a := range aliases {
			if !hasWord(text, strings.ToLower(a.alias)) { // folder names may carry capitals; the note text is lowered
				continue
			}
			sc := memo.DocScope{DocID: memo.DocID(n.Path), Kind: memo.ScopeRepo, Value: a.repo, Source: SourceManual}
			out = append(out, ScopeProposal{Scope: sc, Name: n.Name, Alias: a.alias})
		}
	}
	return dedupeProposals(out)
}

type repoAlias struct{ repo, alias string }

// repoAliases names each repo by its full name, the name without a prefix other repos share ("digitalbtd-"), and the
// first word of that rest when no other repo uses it and it is at least six letters ("insilico").
func repoAliases(repos []string, current string) []repoAlias {
	first := map[string]int{}
	for _, r := range repos {
		first[strings.SplitN(r, "-", 2)[0]]++
	}
	var out []repoAlias
	for _, r := range repos {
		if r == "" || r == homeRepo || r == current || strings.Contains(current, r) {
			continue
		}
		out = append(out, repoAlias{r, r})
		head, rest, ok := strings.Cut(r, "-")
		if !ok || first[head] < 2 {
			continue
		}
		out = append(out, repoAlias{r, rest})
		word, _, _ := strings.Cut(rest, "-")
		if word != rest && len(word) >= 6 && wordUnique(repos, r, word) {
			out = append(out, repoAlias{r, word})
		}
	}
	return out
}

// homeRepo is the name paths.RepoName gives outside a checkout; it names no repository.
const homeRepo = "home"

// wordUnique reports whether word appears in no repo name other than own.
func wordUnique(repos []string, own, word string) bool {
	for _, r := range repos {
		if r != own && strings.Contains(r, word) {
			return false
		}
	}
	return true
}

// hasWord reports whether word occurs in text bounded by non-alphanumeric characters or the ends.
func hasWord(text, word string) bool {
	if word == "" { // a repo folder named "x-" leaves an empty rest; an empty word matches nothing
		return false
	}
	for i := 0; ; {
		j := strings.Index(text[i:], word)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(word)
		if (start == 0 || !isAlnum(text[start-1])) && (end == len(text) || !isAlnum(text[end])) {
			return true
		}
		i = start + 1
	}
}

func isAlnum(c byte) bool { return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' }

// dedupeProposals keeps one proposal per note and repo, in note then repo order.
func dedupeProposals(in []ScopeProposal) []ScopeProposal {
	seen := map[string]bool{}
	var out []ScopeProposal
	for _, p := range in {
		key := string(p.Scope.DocID) + "\x00" + p.Scope.Value
		if !seen[key] {
			seen[key] = true
			out = append(out, p)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Scope.DocID < out[j].Scope.DocID })
	return out
}
