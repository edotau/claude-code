package sqlite

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

type driftPlan struct {
	Kind       string // baseline, adopt, migrate
	Statements []string
	NeedsFKOff bool
	Summary    string
}

func (p driftPlan) empty() bool { return len(p.Statements) == 0 }

func diffCatalogs(live, target dbCatalog, targetDDL string) (driftPlan, error) {
	if live.empty() {
		return driftPlan{
			Kind:       "baseline",
			Statements: []string{strings.TrimSpace(targetDDL)},
			Summary:    catalogSummary("created baseline schema", target),
		}, nil
	}
	var stmts []string
	needsFKOff := false
	rebuilt := map[string]bool{}
	stmts = append(stmts, dropStaleTriggersAndIndexes(live, target)...)
	stmts = append(stmts, diffVirtualTables(live, target)...)
	tblStmts, tblFK, err := diffNormalTables(live, target, rebuilt)
	if err != nil {
		return driftPlan{}, err
	}
	stmts = append(stmts, tblStmts...)
	needsFKOff = needsFKOff || tblFK
	stmts = append(stmts, createIndexesAndTriggers(live, target, rebuilt)...)
	if len(stmts) == 0 {
		return driftPlan{Kind: "adopt", Summary: catalogSummary("adopted matching schema", target)}, nil
	}
	return driftPlan{
		Kind:       "migrate",
		Statements: stmts,
		NeedsFKOff: needsFKOff,
		Summary:    fmt.Sprintf("applied %d drift statement(s)", len(stmts)),
	}, nil
}

func catalogSummary(prefix string, c dbCatalog) string {
	return fmt.Sprintf("%s (%d tables, %d virtual, %d indexes, %d triggers)",
		prefix, len(c.Tables), len(c.VirtualTables), len(c.Indexes), len(c.Triggers))
}

func dropStaleTriggersAndIndexes(live, target dbCatalog) []string {
	var out []string
	for _, name := range sortedKeys(live.Triggers) {
		if want, ok := target.Triggers[name]; !ok || want.NormSQL != live.Triggers[name].NormSQL {
			out = append(out, "DROP TRIGGER IF EXISTS "+quoteIdent(name))
		}
	}
	for _, name := range sortedKeys(live.Indexes) {
		if want, ok := target.Indexes[name]; !ok || want.NormSQL != live.Indexes[name].NormSQL {
			out = append(out, "DROP INDEX IF EXISTS "+quoteIdent(name))
		}
	}
	return out
}

func diffVirtualTables(live, target dbCatalog) []string {
	var out []string
	for _, name := range sortedKeys(live.VirtualTables) {
		if _, ok := target.VirtualTables[name]; !ok {
			out = append(out, "DROP TABLE "+quoteIdent(name))
		}
	}
	for _, name := range sortedKeys(target.VirtualTables) {
		want := target.VirtualTables[name]
		have, ok := live.VirtualTables[name]
		if !ok {
			out = append(out, want.RawSQL)
		} else if have.NormSQL != want.NormSQL {
			out = append(out, "DROP TABLE "+quoteIdent(name), want.RawSQL)
		}
	}
	return out
}

func diffNormalTables(live, target dbCatalog, rebuilt map[string]bool) ([]string, bool, error) {
	var out []string
	needsFKOff := false
	for _, name := range sortedKeys(target.Tables) {
		want := target.Tables[name]
		have, ok := live.Tables[name]
		if !ok {
			out = append(out, want.RawSQL)
			continue
		}
		if sameTableSchema(have, want) {
			continue
		}
		if addStmts, ok := additiveColumnStmts(have, want); ok {
			out = append(out, addStmts...)
			continue
		}
		rbStmts, err := rebuildTableStmts(have, want)
		if err != nil {
			return nil, false, err
		}
		out = append(out, rbStmts...)
		rebuilt[name] = true
		needsFKOff = true
	}
	for _, name := range sortedKeys(live.Tables) {
		if _, ok := target.Tables[name]; !ok {
			out = append(out, "DROP TABLE "+quoteIdent(name))
			needsFKOff = true
		}
	}
	return out, needsFKOff, nil
}

func createIndexesAndTriggers(live, target dbCatalog, rebuilt map[string]bool) []string {
	var out []string
	for _, name := range sortedKeys(target.Indexes) {
		want := target.Indexes[name]
		have, ok := live.Indexes[name]
		if !ok || have.NormSQL != want.NormSQL || rebuilt[want.Table] {
			out = append(out, want.RawSQL)
		}
	}
	for _, name := range sortedKeys(target.Triggers) {
		want := target.Triggers[name]
		have, ok := live.Triggers[name]
		if !ok || have.NormSQL != want.NormSQL || rebuilt[want.Table] {
			out = append(out, want.RawSQL)
		}
	}
	return out
}

func sameTableSchema(a, b tableInfo) bool {
	if len(a.Columns) != len(b.Columns) || a.WithoutRowID != b.WithoutRowID || a.Strict != b.Strict {
		return false
	}
	if !slices.Equal(a.ForeignKeys, b.ForeignKeys) || !slices.Equal(a.Checks, b.Checks) ||
		!slices.Equal(a.UniqueSets, b.UniqueSets) {
		return false
	}
	for name, colA := range a.ColByName {
		colB, ok := b.ColByName[name]
		if !ok || !sameColumn(colA, colB) {
			return false
		}
	}
	return true
}

func sameColumn(a, b columnInfo) bool {
	return a.Type == b.Type && a.NotNull == b.NotNull && a.Default == b.Default &&
		a.PK == b.PK && a.Hidden == b.Hidden && a.Collation == b.Collation && a.GenDef == b.GenDef
}

func additiveColumnStmts(live, target tableInfo) ([]string, bool) {
	if len(target.Columns) <= len(live.Columns) || live.WithoutRowID != target.WithoutRowID ||
		live.Strict != target.Strict || !slices.Equal(live.ForeignKeys, target.ForeignKeys) ||
		!slices.Equal(live.Checks, target.Checks) || !slices.Equal(live.UniqueSets, target.UniqueSets) {
		return nil, false
	}
	for name, colA := range live.ColByName {
		colB, ok := target.ColByName[name]
		if !ok || !sameColumn(colA, colB) {
			return nil, false
		}
	}
	var stmts []string
	for _, col := range target.Columns {
		key := strings.ToLower(col.Name)
		if _, exists := live.ColByName[key]; exists {
			continue
		}
		def, ok := target.ColumnDefs[key]
		upper := strings.ToUpper(def)
		if !ok || col.PK != 0 || col.Hidden != 0 || (col.NotNull && col.Default == "") ||
			isNonConstantDefault(col.Default) || strings.Contains(upper, "UNIQUE") || strings.Contains(upper, "REFERENCES") {
			return nil, false
		}
		stmts = append(stmts, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s", quoteIdent(target.Name), def))
	}
	return stmts, len(stmts) > 0
}

func isNonConstantDefault(dflt string) bool {
	d := strings.ToUpper(strings.TrimSpace(dflt))
	if d == "" {
		return false
	}
	return strings.HasPrefix(d, "(") || d == "CURRENT_TIME" || d == "CURRENT_DATE" || d == "CURRENT_TIMESTAMP"
}

func rebuildTableStmts(live, target tableInfo) ([]string, error) {
	tmpName := target.Name + "__new"
	createTmp, err := rewriteCreateTableName(target.RawSQL, tmpName)
	if err != nil {
		return nil, err
	}
	var dstCols, srcExprs []string
	for _, col := range target.Columns {
		if col.Hidden != 0 {
			continue // generated columns are recomputed by SQLite on insert
		}
		old, ok := live.ColByName[strings.ToLower(col.Name)]
		if !ok {
			continue
		}
		q := quoteIdent(col.Name)
		dstCols = append(dstCols, q)
		if col.NotNull && !old.NotNull && col.Default != "" {
			srcExprs = append(srcExprs, fmt.Sprintf("COALESCE(%s, %s)", q, col.Default))
		} else {
			srcExprs = append(srcExprs, q)
		}
	}
	if len(dstCols) == 0 && len(live.Columns) > 0 {
		return nil, fmt.Errorf("sqlite: rebuild %s has no common columns with live table; refusing destructive drop", target.Name)
	}
	stmts := []string{createTmp}
	if len(dstCols) > 0 {
		stmts = append(stmts, fmt.Sprintf("INSERT INTO %s(%s) SELECT %s FROM %s",
			quoteIdent(tmpName), strings.Join(dstCols, ", "), strings.Join(srcExprs, ", "), quoteIdent(target.Name)))
	}
	stmts = append(stmts,
		"DROP TABLE "+quoteIdent(target.Name),
		fmt.Sprintf("ALTER TABLE %s RENAME TO %s", quoteIdent(tmpName), quoteIdent(target.Name)),
	)
	return stmts, nil
}

func rewriteCreateTableName(rawSQL, newName string) (string, error) {
	lower := strings.ToLower(rawSQL)
	idx := strings.Index(lower, "create table")
	if idx < 0 {
		return "", fmt.Errorf("sqlite: unexpected CREATE TABLE syntax: %q", rawSQL)
	}
	pos := skipSpace(rawSQL, idx+len("create table"))
	if strings.HasPrefix(lower[pos:], "if not exists") {
		pos = skipSpace(rawSQL, pos+len("if not exists"))
	}
	tok := firstToken(rawSQL[pos:])
	if tok == "" {
		return "", fmt.Errorf("sqlite: missing table name in %q", rawSQL)
	}
	return rawSQL[:pos] + quoteIdent(newName) + rawSQL[pos+len(tok):], nil
}

// verifyPlanInMemory replays live schema DDL in memory, runs plan.Statements, and proves zero remaining drift.
func verifyPlanInMemory(ctx context.Context, live, target dbCatalog, plan driftPlan) error {
	mem, err := OpenMemory()
	if err != nil {
		return err
	}
	defer func() { _ = mem.Close() }()
	if _, err := mem.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	for _, name := range sortedKeys(live.Tables) {
		if _, err := mem.ExecContext(ctx, live.Tables[name].RawSQL); err != nil {
			return fmt.Errorf("sqlite: dry-run seed table %s: %w", name, err)
		}
	}
	for _, name := range sortedKeys(live.VirtualTables) {
		if _, err := mem.ExecContext(ctx, live.VirtualTables[name].RawSQL); err != nil {
			return fmt.Errorf("sqlite: dry-run seed vtab %s: %w", name, err)
		}
	}
	for _, name := range sortedKeys(live.Indexes) {
		if _, err := mem.ExecContext(ctx, live.Indexes[name].RawSQL); err != nil {
			return fmt.Errorf("sqlite: dry-run seed index %s: %w", name, err)
		}
	}
	for _, name := range sortedKeys(live.Triggers) {
		if _, err := mem.ExecContext(ctx, live.Triggers[name].RawSQL); err != nil {
			return fmt.Errorf("sqlite: dry-run seed trigger %s: %w", name, err)
		}
	}
	if _, err := mem.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		return err
	}
	if _, err := execDriftPlan(ctx, mem, plan, 0, 0); err != nil {
		return fmt.Errorf("sqlite: dry-run plan failed: %w", err)
	}
	after, err := loadCatalog(ctx, mem)
	if err != nil {
		return err
	}
	rem, err := diffCatalogs(after, target, "")
	if err != nil {
		return err
	}
	if !rem.empty() {
		return fmt.Errorf("sqlite: dry-run left %d unresolved drift statement(s)", len(rem.Statements))
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
