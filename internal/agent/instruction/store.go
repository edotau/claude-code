package instruction

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/platform/sqlite"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

const guidanceSchemaVersion = 1

var _ = schemas.Register(schemas.Format{
	Name:    "guidance-db",
	Owner:   "internal/agent/instruction",
	Kind:    schemas.Derived,
	Glob:    func() string { return DBPath(paths.ConfigDir()) },
	Version: guidanceSchemaVersion,
	Keep:    "derived; rebuilt by claude-code index --write",
})

// Section is one pre-chunked markdown section indexed in guidance.db.
type Section struct {
	File     string   `json:"file"`
	Heading  string   `json:"heading"`
	Title    string   `json:"title"`
	Tier     Tier     `json:"tier"`
	Scope    string   `json:"scope"`
	Globs    []string `json:"globs,omitempty"`
	Tags     string   `json:"tags,omitempty"`
	WhenText string   `json:"when_text,omitempty"`
	Body     string   `json:"body"`
	Chars    int      `json:"chars"`
	Priority int      `json:"priority"`
}

// BuildStats reports what RebuildDB wrote or confirmed current.
type BuildStats struct {
	Path        string `json:"path"`
	Files       int    `json:"files"`
	Sections    int    `json:"sections"`
	Bytes       int    `json:"bytes"`
	Rebuilt     bool   `json:"rebuilt"`
	Fingerprint string `json:"fingerprint"`
}

// DBPath returns the guidance.db location under state/harness/instruction/ for root.
func DBPath(root string) string {
	absRoot, err1 := filepath.Abs(root)
	absCfg, err2 := filepath.Abs(paths.ConfigDir())
	if err1 == nil && err2 == nil && absRoot == absCfg {
		return filepath.Join(paths.StateDir(), "instruction", "guidance.db")
	}
	return filepath.Join(root, "state", "harness", "instruction", "guidance.db")
}

// RebuildDB rebuilds state/harness/guidance.db from rules/manifest.json and its markdown sources.
func RebuildDB(root string, force bool) (BuildStats, error) {
	return RebuildDBContext(context.Background(), root, force)
}

// RebuildDBContext is RebuildDB that stops before the next phase once ctx is done.
func RebuildDBContext(ctx context.Context, root string, force bool) (BuildStats, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return BuildStats{}, err
	}
	m, mHash, err := LoadManifest(root)
	if err != nil {
		return BuildStats{}, err
	}
	if err := ctx.Err(); err != nil {
		return BuildStats{}, err
	}
	all, stamp, err := listSources(root, m, mHash) // stamped before the read, so an edit during it is seen next time
	if err != nil {
		return BuildStats{}, err
	}
	sections, filesCount, fp, err := collectSections(root, m, mHash, all)
	if err != nil {
		return BuildStats{}, err
	}
	dbPath := DBPath(root)
	totalBytes := sectionBytes(sections)
	if gotFP, gotStamp, at := dbMeta(dbPath); !force && gotFP == fp {
		if gotStamp != stamp || !stampFresh(at) { // same content: record the stamp so the next prompts skip this check
			err = setStamp(ctx, dbPath, stamp)
		}
		return BuildStats{Path: dbPath, Files: filesCount, Sections: len(sections), Bytes: totalBytes, Fingerprint: fp}, err
	}
	if err := ctx.Err(); err != nil {
		return BuildStats{}, err
	}
	if err := writeGuidanceDB(dbPath, sections, fp, stamp); err != nil {
		return BuildStats{}, err
	}
	return BuildStats{Path: dbPath, Files: filesCount, Sections: len(sections), Bytes: totalBytes, Rebuilt: true, Fingerprint: fp}, nil
}

// DBStale reports whether guidance.db is missing or behind rules/manifest.json and its sources.
func DBStale(root string) (bool, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return true, err
	}
	m, mHash, err := LoadManifest(root)
	if err != nil {
		return true, err
	}
	if !m.IsEnabled() {
		return false, nil
	}
	all, _, err := listSources(root, m, mHash)
	if err != nil {
		return true, err
	}
	_, _, fp, err := collectSections(root, m, mHash, all)
	if err != nil {
		return true, err
	}
	got, _, _ := dbMeta(DBPath(root))
	return got != fp, nil
}

func sectionBytes(secs []Section) int {
	n := 0
	for _, s := range secs {
		n += s.Chars
	}
	return n
}

// dbMeta reads the stored content fingerprint, source stamp and its time; all empty for a missing or unreadable db.
func dbMeta(dbPath string) (fp, stamp, stampAt string) {
	if !paths.IsFile(dbPath) {
		return "", "", ""
	}
	db, err := sqlite.Open(dbPath, sqlite.Options{ReadOnly: true})
	if err != nil {
		return "", "", ""
	}
	defer db.Close()
	ctx := context.Background()
	return metaValue(ctx, db, "fingerprint"), metaValue(ctx, db, metaStamp), metaValue(ctx, db, metaStampAt)
}

// The source stamp (manifest hash plus each source's path, size and mtime) and the unix second its content was checked.
const metaStamp, metaStampAt = "stamp", "stamp_at"

// stampTTL bounds how long a matching stamp replaces the content check: a same-size, same-mtime edit waits it out.
var stampTTL = 10 * time.Minute

// stampFresh reports whether a content check stored at unix second at is younger than stampTTL.
func stampFresh(at string) bool {
	sec, err := strconv.ParseInt(at, 10, 64)
	age := time.Since(time.Unix(sec, 0))
	return err == nil && age >= 0 && age < stampTTL // a future time (clock stepped back) is never fresh
}

// metaValue is meta[key], "" when absent or unreadable.
func metaValue(ctx context.Context, db *sql.DB, key string) string {
	var v string
	if err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v); err != nil {
		return ""
	}
	return v
}

// setStamp records stamp on an otherwise unchanged db.
func setStamp(ctx context.Context, dbPath, stamp string) error {
	db, err := sqlite.Open(dbPath, sqlite.Options{})
	if err != nil {
		return fmt.Errorf("open guidance db: %w", err)
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?), (?, ?)`,
		metaStamp, stamp, metaStampAt, strconv.FormatInt(time.Now().Unix(), 10))
	return err
}

// sourceStamp is listSources' stamp alone: the check a prompt pays instead of reading every source.
func sourceStamp(root string, m Manifest, mHash string) (string, error) {
	_, stamp, err := listSources(root, m, mHash)
	return stamp, err
}

// listSources walks the manifest roots once: every markdown path, plus a stamp of the manifest hash, sizes and mtimes.
func listSources(root string, m Manifest, mHash string) (all []string, stamp string, err error) {
	h := sha256.New()
	fmt.Fprintf(h, "v%d:%s\n", guidanceSchemaVersion, mHash)
	err = walkMarkdownFiles(root, m.roots(), func(rel string, d fs.DirEntry) error {
		info, err := d.Info()
		if err != nil {
			return err
		}
		all = append(all, rel)
		fmt.Fprintf(h, "%s\x00%d\x00%d\n", rel, info.Size(), info.ModTime().UnixNano())
		return nil
	})
	return all, hex.EncodeToString(h.Sum(nil)), err
}

func collectSections(root string, m Manifest, mHash string, all []string) ([]Section, int, string, error) {
	files, specs := resolveManifestFiles(m, all)
	h := sha256.New()
	_, _ = h.Write([]byte("v" + strconv.Itoa(guidanceSchemaVersion) + ":" + mHash + "\n"))
	var out []Section
	filesCount := 0
	for _, rel := range files {
		ov := m.Overrides[rel]
		if ov.Skip {
			continue
		}
		filesCount++
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			return nil, 0, "", fmt.Errorf("read %s: %w", rel, err)
		}
		_, _ = h.Write([]byte(rel + "\x00"))
		_, _ = h.Write(raw)
		_, _ = h.Write([]byte("\x00"))
		fm, body := textutil.ParseFrontmatter(string(raw))
		for _, sec := range ChunkMarkdown(rel, body, fm, specs[rel], ov) {
			so, ok := ov.Sections[sec.Heading]
			if ok {
				sec = applySectionOverride(sec, so)
			}
			if !so.Skip {
				out = append(out, sec)
			}
		}
	}
	return out, filesCount, hex.EncodeToString(h.Sum(nil)), nil
}

func resolveManifestFiles(m Manifest, all []string) ([]string, map[string]SourceSpec) {
	picked := map[string]SourceSpec{}
	var order []string
	for _, rel := range all {
		for _, src := range m.Sources {
			if !paths.GlobMatch(paths.CleanGlob(src.Glob), rel) || matchesAny(src.Exclude, rel) {
				continue
			}
			if _, seen := picked[rel]; !seen {
				picked[rel] = src
				order = append(order, rel)
			}
			break
		}
	}
	slices.Sort(order)
	return order, picked
}

// walkMarkdownFiles calls visit with the root-relative slash path of every regular .md file under tops, in walk order.
func walkMarkdownFiles(root string, tops []string, visit func(rel string, d fs.DirEntry) error) error {
	for _, top := range tops {
		base := filepath.Join(root, filepath.FromSlash(top))
		if !paths.IsDir(base) {
			continue
		}
		err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				return skipWalkDir(top, rel, d.Name())
			}
			if d.Type().IsRegular() && filepath.Ext(p) == ".md" {
				return visit(rel, d)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// skipWalkDir skips synced skills and, under a "." root only, hidden dirs (.git etc.); explicit roots walk them.
func skipWalkDir(top, rel, name string) error {
	if rel == "skills/synced" || (top == "." && rel != "." && strings.HasPrefix(name, ".")) {
		return filepath.SkipDir
	}
	return nil
}

func matchesAny(globs []string, rel string) bool {
	for _, g := range globs {
		if paths.GlobMatch(paths.CleanGlob(g), rel) {
			return true
		}
	}
	return false
}

// ChunkMarkdown splits body into self-contained ## Heading chunks while ignoring # lines inside code fences.
func ChunkMarkdown(rel, body string, fm map[string]any, src SourceSpec, ov Override) []Section {
	meta := buildSectionMeta(rel, fm, src, ov)
	title, chunks := splitMarkdownHeadings(body)
	meta.Title = title
	var out []Section
	for _, c := range chunks {
		text := strings.TrimSpace(c.body)
		if text == "" {
			continue
		}
		sec := meta
		sec.Heading = c.heading
		sec.Body = text
		sec.Chars = len(text)
		out = append(out, sec)
	}
	return out
}

func buildSectionMeta(rel string, fm map[string]any, src SourceSpec, ov Override) Section {
	tier := src.Tier
	if ov.Tier != "" {
		tier = ov.Tier
	}
	scope := src.Scope
	if s := cleanText(fm["scope"]); s != "" {
		scope = s
	} else if s := skillScope(fm); s != "" {
		scope = s
	}
	if ov.Scope != "" {
		scope = ov.Scope
	}
	globs := skillGlobs(fm)
	if len(ov.Paths) > 0 {
		globs = ov.Paths
	}
	whenText := cleanText(fm["when"])
	if whenText == "" {
		whenText = cleanText(fm["description"])
	}
	prio := src.Priority
	if ov.Priority != 0 {
		prio = ov.Priority
	}
	return Section{
		File: rel, Tier: tier, Scope: scope, Globs: globs,
		Tags: strings.Join(ov.Tags, " "), WhenText: whenText, Priority: prio,
	}
}

// applySectionOverride applies Override.Sections[heading] to one section: paths, scope, tier, priority, tags.
func applySectionOverride(sec Section, ov SectionOverride) Section {
	if len(ov.Paths) > 0 {
		sec.Globs = ov.Paths
	}
	sec.Scope = cmp.Or(ov.Scope, sec.Scope)
	sec.Tier = cmp.Or(ov.Tier, sec.Tier)
	sec.Priority = cmp.Or(ov.Priority, sec.Priority)
	if len(ov.Tags) > 0 {
		sec.Tags = strings.Join(ov.Tags, " ")
	}
	return sec
}

type mdChunk struct{ heading, body string }

func splitMarkdownHeadings(body string) (string, []mdChunk) {
	var title string
	var chunks []mdChunk
	curHeading := "Overview"
	var buf []string
	inFence := false
	flush := func() {
		if text := strings.TrimSpace(strings.Join(buf, "\n")); text != "" {
			chunks = append(chunks, mdChunk{heading: curHeading, body: text})
		}
		buf = nil
	}
	for line := range strings.SplitSeq(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			buf = append(buf, line)
			continue
		}
		if !inFence && strings.HasPrefix(line, "# ") && title == "" {
			title = strings.TrimSpace(strings.TrimPrefix(line, "# "))
			continue
		}
		if !inFence && strings.HasPrefix(line, "## ") {
			flush()
			curHeading = strings.TrimSpace(strings.TrimPrefix(line, "## "))
			continue
		}
		buf = append(buf, line)
	}
	flush()
	return title, chunks
}

var guidanceDDL = []string{
	`DROP TRIGGER IF EXISTS sections_ai`,
	`DROP TRIGGER IF EXISTS sections_ad`,
	`DROP TABLE IF EXISTS sections_fts`,
	`DROP TABLE IF EXISTS sections`,
	`DROP TABLE IF EXISTS meta`,
	`CREATE TABLE sections(
		id INTEGER PRIMARY KEY,
		file TEXT NOT NULL,
		heading TEXT NOT NULL,
		title TEXT NOT NULL,
		tier TEXT NOT NULL,
		scope TEXT NOT NULL,
		paths_json TEXT NOT NULL,
		tags TEXT NOT NULL,
		when_text TEXT NOT NULL,
		body TEXT NOT NULL,
		chars INTEGER NOT NULL,
		priority INTEGER NOT NULL
	)`,
	`CREATE INDEX sections_tier ON sections(tier)`,
	`CREATE VIRTUAL TABLE sections_fts USING fts5(
		heading, title, tags, when_text, body,
		content='sections', content_rowid='id', tokenize='porter unicode61'
	)`,
	`CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
}

func writeGuidanceDB(dbPath string, sections []Section, fp, stamp string) error {
	db, err := sqlite.Open(dbPath, sqlite.Options{})
	if err != nil {
		return fmt.Errorf("open guidance db: %w", err)
	}
	defer db.Close()
	ctx := context.Background()
	return sqlite.Tx(ctx, db, func(tx *sql.Tx) error {
		for _, stmt := range guidanceDDL {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("guidance schema: %w", err)
			}
		}
		ins, err := tx.PrepareContext(ctx, `INSERT INTO sections(file, heading, title, tier, scope, paths_json, tags, when_text, body, chars, priority)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer ins.Close()
		for _, s := range sections {
			pj, _ := json.Marshal(s.Globs)
			if _, err := ins.ExecContext(ctx, s.File, s.Heading, s.Title, s.Tier, s.Scope, string(pj), s.Tags, s.WhenText, s.Body, s.Chars, s.Priority); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sections_fts(sections_fts) VALUES('rebuild')`); err != nil {
			return err
		}
		for k, v := range map[string]string{
			"version":     strconv.Itoa(guidanceSchemaVersion),
			"fingerprint": fp,
			"sections":    strconv.Itoa(len(sections)),
			metaStamp:     stamp,
			metaStampAt:   strconv.FormatInt(time.Now().Unix(), 10),
		} {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`, k, v); err != nil {
				return err
			}
		}
		return nil
	})
}
