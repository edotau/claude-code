package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

type dbCatalog struct {
	Tables        map[string]tableInfo
	VirtualTables map[string]vtabInfo
	Indexes       map[string]objectInfo
	Triggers      map[string]objectInfo
}

type vtabInfo struct {
	objectInfo
	Columns         []string
	ExternalContent bool
}

type tableInfo struct {
	Name          string
	RawSQL        string
	Columns       []columnInfo
	ColByName     map[string]columnInfo
	ColumnDefs    map[string]string
	ForeignKeys   []fkInfo
	Checks        []string
	Deferrables   []string
	UniqueSets    []string
	WithoutRowID  bool
	Strict        bool
	Autoincrement bool
	PKDesc        bool
}

type columnInfo struct {
	Name      string
	Type      string
	NotNull   bool
	Default   string
	PK        int
	Hidden    int
	Collation string
	GenDef    string
}

type fkInfo struct {
	Table    string
	From     string
	To       string
	OnUpdate string
	OnDelete string
}

type objectInfo struct {
	Name    string
	Table   string
	RawSQL  string
	NormSQL string
}

func (c dbCatalog) empty() bool {
	return len(c.Tables) == 0 && len(c.VirtualTables) == 0 && len(c.Indexes) == 0 && len(c.Triggers) == 0
}

func loadTargetCatalog(_ context.Context, ddl string) (dbCatalog, error) {
	entry := cachedDDL(ddl)
	entry.once.Do(func() {
		mem, err := OpenMemory()
		if err != nil {
			entry.err = err
			return
		}
		defer func() { _ = mem.Close() }()
		if _, err := mem.ExecContext(context.Background(), ddl); err != nil {
			entry.err = fmt.Errorf("sqlite: parse target schema: %w", err)
			return
		}
		entry.cat, entry.err = loadCatalog(context.Background(), mem)
	})
	return entry.cat, entry.err
}

func loadCatalog(ctx context.Context, db *sql.DB) (dbCatalog, error) {
	cat := dbCatalog{
		Tables:        map[string]tableInfo{},
		VirtualTables: map[string]vtabInfo{},
		Indexes:       map[string]objectInfo{},
		Triggers:      map[string]objectInfo{},
	}
	rows, err := db.QueryContext(ctx, `SELECT type, name, tbl_name, sql FROM sqlite_schema
		WHERE name NOT LIKE 'sqlite_%' AND sql IS NOT NULL ORDER BY name`)
	if err != nil {
		return cat, fmt.Errorf("sqlite: read sqlite_schema: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var rawTables, rawVtabs []objectInfo
	for rows.Next() {
		var typ string
		var obj objectInfo
		if err := rows.Scan(&typ, &obj.Name, &obj.Table, &obj.RawSQL); err != nil {
			return cat, err
		}
		obj.NormSQL = normalizeSQL(obj.RawSQL)
		switch typ {
		case "table":
			if strings.HasPrefix(obj.NormSQL, "create virtual table ") {
				rawVtabs = append(rawVtabs, obj)
			} else {
				rawTables = append(rawTables, obj)
			}
		case "index":
			cat.Indexes[obj.Name] = obj
		case "trigger":
			cat.Triggers[obj.Name] = obj
		}
	}
	if err := rows.Err(); err != nil {
		return cat, err
	}
	if err := populateCatalogTables(ctx, db, &cat, rawVtabs, rawTables); err != nil {
		return cat, err
	}
	return cat, nil
}

func populateCatalogTables(ctx context.Context, db *sql.DB, cat *dbCatalog, rawVtabs, rawTables []objectInfo) error {
	for _, obj := range rawVtabs {
		vt, err := inspectVirtualTable(ctx, db, obj)
		if err != nil {
			return err
		}
		cat.VirtualTables[obj.Name] = vt
	}
	for _, obj := range rawTables {
		if isVirtualShadow(obj.Name, cat.VirtualTables) {
			continue
		}
		tbl, err := inspectTable(ctx, db, obj)
		if err != nil {
			return err
		}
		cat.Tables[obj.Name] = tbl
	}
	return nil
}

func inspectVirtualTable(ctx context.Context, db *sql.DB, obj objectInfo) (vtabInfo, error) {
	cols, err := loadTableColumns(ctx, db, obj.Name)
	if err != nil {
		return vtabInfo{}, err
	}
	names := make([]string, 0, len(cols))
	for _, c := range cols {
		if c.Hidden == 0 {
			names = append(names, c.Name)
		}
	}
	return vtabInfo{objectInfo: obj, Columns: names, ExternalContent: isExternalContentFTS(obj.NormSQL)}, nil
}

func isExternalContentFTS(norm string) bool {
	for i := 0; i < len(norm); i++ {
		if !strings.HasPrefix(norm[i:], "content") {
			continue
		}
		if (i > 0 && isIdentChar(norm[i-1])) || (i+7 < len(norm) && isIdentChar(norm[i+7])) {
			continue
		}
		j := skipSpace(norm, i+7)
		if j >= len(norm) || norm[j] != '=' {
			continue
		}
		val := strings.TrimSpace(norm[skipSpace(norm, j+1):])
		if val == "" || strings.HasPrefix(val, "''") || strings.HasPrefix(val, `""`) {
			return false
		}
		return true
	}
	return false
}

func isVirtualShadow(name string, vtabs map[string]vtabInfo) bool {
	for vname := range vtabs {
		for _, suffix := range []string{"_config", "_content", "_data", "_docsize", "_idx", "_vocab"} {
			if name == vname+suffix {
				return true
			}
		}
	}
	return false
}

func inspectTable(ctx context.Context, db *sql.DB, obj objectInfo) (tableInfo, error) {
	cols, err := loadTableColumns(ctx, db, obj.Name)
	if err != nil {
		return tableInfo{}, err
	}
	fks, err := loadTableForeignKeys(ctx, db, obj.Name)
	if err != nil {
		return tableInfo{}, err
	}
	uniques, err := loadTableUniques(ctx, db, obj.Name)
	if err != nil {
		return tableInfo{}, err
	}
	colDefs := extractColumnDefs(obj.RawSQL)
	byName := make(map[string]columnInfo, len(cols))
	for i := range cols {
		key := strings.ToLower(cols[i].Name)
		cols[i].Collation = extractCollation(colDefs[key])
		if cols[i].Hidden == 2 || cols[i].Hidden == 3 {
			cols[i].GenDef = normalizeSQL(colDefs[key])
		}
		byName[key] = cols[i]
	}
	norm := obj.NormSQL
	return tableInfo{
		Name:          obj.Name,
		RawSQL:        obj.RawSQL,
		Columns:       cols,
		ColByName:     byName,
		ColumnDefs:    colDefs,
		ForeignKeys:   fks,
		Checks:        extractChecks(obj.RawSQL),
		Deferrables:   extractDeferrables(obj.RawSQL),
		UniqueSets:    uniques,
		WithoutRowID:  strings.Contains(norm, "without rowid"),
		Strict:        strings.HasSuffix(norm, " strict") || strings.Contains(norm, " strict,"),
		Autoincrement: strings.Contains(norm, "autoincrement"),
		PKDesc:        strings.Contains(norm, "primary key desc"),
	}, nil
}

func loadTableColumns(ctx context.Context, db *sql.DB, table string) ([]columnInfo, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_xinfo("+quoteIdent(table)+")")
	if err != nil {
		return nil, fmt.Errorf("sqlite: table_xinfo %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	var cols []columnInfo
	for rows.Next() {
		var cid, notnull, pk, hidden int
		var name, colType string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notnull, &dflt, &pk, &hidden); err != nil {
			return nil, err
		}
		if hidden == 1 {
			continue // skip internal rowid/hidden columns; retain normal (0) and generated (2/3) columns
		}
		cols = append(cols, columnInfo{
			Name:    name,
			Type:    strings.ToUpper(strings.TrimSpace(colType)),
			NotNull: notnull != 0,
			Default: strings.TrimSpace(dflt.String),
			PK:      pk,
			Hidden:  hidden,
		})
	}
	return cols, rows.Err()
}

func loadTableForeignKeys(ctx context.Context, db *sql.DB, table string) ([]fkInfo, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_list("+quoteIdent(table)+")")
	if err != nil {
		return nil, fmt.Errorf("sqlite: foreign_key_list %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	type fkPart struct {
		seq      int
		table    string
		from, to string
		onUpd    string
		onDel    string
	}
	grouped := map[int][]fkPart{}
	for rows.Next() {
		var id, seq int
		var tbl, from, onUpd, onDel, match string
		var to sql.NullString
		if err := rows.Scan(&id, &seq, &tbl, &from, &to, &onUpd, &onDel, &match); err != nil {
			return nil, err
		}
		grouped[id] = append(grouped[id], fkPart{
			seq: seq, table: strings.ToLower(tbl), from: strings.ToLower(from), to: strings.ToLower(to.String),
			onUpd: strings.ToUpper(onUpd), onDel: strings.ToUpper(onDel),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]fkInfo, 0, len(grouped))
	for _, parts := range grouped {
		slices.SortFunc(parts, func(a, b fkPart) int { return a.seq - b.seq })
		froms, tos := make([]string, len(parts)), make([]string, len(parts))
		for i, p := range parts {
			froms[i], tos[i] = p.from, p.to
		}
		out = append(out, fkInfo{
			Table: parts[0].table, From: strings.Join(froms, ","), To: strings.Join(tos, ","),
			OnUpdate: parts[0].onUpd, OnDelete: parts[0].onDel,
		})
	}
	slices.SortFunc(out, compareFK)
	return out, nil
}

func compareFK(a, b fkInfo) int {
	for _, pair := range [][2]string{
		{a.Table, b.Table}, {a.From, b.From}, {a.To, b.To}, {a.OnUpdate, b.OnUpdate}, {a.OnDelete, b.OnDelete},
	} {
		if pair[0] != pair[1] {
			return strings.Compare(pair[0], pair[1])
		}
	}
	return 0
}

func loadTableUniques(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA index_list("+quoteIdent(table)+")")
	if err != nil {
		return nil, fmt.Errorf("sqlite: index_list %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	var idxNames []string
	for rows.Next() {
		var seq, unique, partial int
		var name, origin string
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			return nil, err
		}
		if origin == "u" || origin == "pk" {
			idxNames = append(idxNames, name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var sets []string
	for _, idx := range idxNames {
		cols, err := loadIndexCols(ctx, db, idx)
		if err != nil {
			return nil, err
		}
		sets = append(sets, strings.Join(cols, ","))
	}
	slices.Sort(sets)
	return sets, nil
}

func loadIndexCols(ctx context.Context, db *sql.DB, idx string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA index_xinfo("+quoteIdent(idx)+")")
	if err != nil {
		return nil, fmt.Errorf("sqlite: index_xinfo %s: %w", idx, err)
	}
	defer func() { _ = rows.Close() }()
	var cols []string
	for rows.Next() {
		var seqno, cid, desc, key int
		var name sql.NullString
		var coll string
		if err := rows.Scan(&seqno, &cid, &name, &desc, &coll, &key); err != nil {
			return nil, err
		}
		if key == 0 {
			continue
		}
		cols = append(cols, fmt.Sprintf("%s:%s:%d", strings.ToLower(name.String), strings.ToUpper(coll), desc))
	}
	return cols, rows.Err()
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// stripSQLComments removes SQL -- and /* */ comments outside quoted literals and identifiers.
func stripSQLComments(s string) string {
	if !strings.Contains(s, "--") && !strings.Contains(s, "/*") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	var q byte
	for i := 0; i < len(s); i++ {
		if q != 0 {
			q, i = writeQuoted(s, &b, q, i)
			continue
		}
		if s[i] == '-' && i+1 < len(s) && s[i+1] == '-' {
			i = skipLineComment(s, i+2)
			b.WriteByte('\n')
			continue
		}
		if s[i] == '/' && i+1 < len(s) && s[i+1] == '*' {
			i = skipBlockComment(s, i+2)
			b.WriteByte(' ')
			continue
		}
		if s[i] == '\'' || s[i] == '"' || s[i] == '`' || s[i] == '[' {
			q = s[i]
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func writeQuoted(s string, b *strings.Builder, q byte, i int) (byte, int) {
	c := s[i]
	b.WriteByte(c)
	if q == '[' {
		if c == ']' {
			return 0, i
		}
		return q, i
	}
	if c == q {
		if i+1 < len(s) && s[i+1] == q {
			b.WriteByte(s[i+1])
			return q, i + 1
		}
		return 0, i
	}
	return q, i
}

func skipLineComment(s string, i int) int {
	for i < len(s) && s[i] != '\n' {
		i++
	}
	return i
}

func skipBlockComment(s string, i int) int {
	for i+1 < len(s) {
		if s[i] == '*' && s[i+1] == '/' {
			return i + 1
		}
		i++
	}
	return len(s) - 1
}

// normalizeSQL canonicalizes DDL outside single/double quotes so whitespace and IF NOT EXISTS never look like drift.
func normalizeSQL(s string) string {
	s = stripSQLComments(s)
	var b strings.Builder
	b.Grow(len(s))
	var quote byte
	needSpace := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			b.WriteByte(c)
			if c == quote {
				if i+1 < len(s) && s[i+1] == quote {
					b.WriteByte(s[i+1])
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			writeQuoteSpace(&b, c, needSpace)
			needSpace, quote = false, c
			b.WriteByte(c)
			continue
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			needSpace = b.Len() > 0
			continue
		}
		if c == '(' || c == ')' || c == ',' || c == ';' {
			needSpace = false
			b.WriteByte(c)
			continue
		}
		if needSpace && b.Len() > 0 {
			if last := b.String()[b.Len()-1]; last != '(' && last != ',' {
				b.WriteByte(' ')
			}
			needSpace = false
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return stripIfNotExists(strings.TrimSuffix(strings.TrimSpace(b.String()), ";"))
}

func writeQuoteSpace(b *strings.Builder, q byte, needSpace bool) {
	if !needSpace || b.Len() == 0 {
		return
	}
	if q == '"' {
		if last := b.String()[b.Len()-1]; last == '(' || last == ',' {
			return
		}
	}
	b.WriteByte(' ')
}

func stripIfNotExists(out string) string {
	for _, old := range []string{
		"create table if not exists ", "create unique index if not exists ",
		"create index if not exists ", "create trigger if not exists ",
		"create virtual table if not exists ",
	} {
		if strings.HasPrefix(out, old) {
			return strings.Replace(out, " if not exists ", " ", 1)
		}
	}
	return out
}

func extractChecks(rawSQL string) []string {
	rawSQL = stripSQLComments(rawSQL)
	lower := asciiLower(rawSQL)
	var out []string
	var q byte
	for i := 0; i < len(rawSQL); i++ {
		if q = stepQuote(rawSQL[i], q); q != 0 {
			continue
		}
		if !strings.HasPrefix(lower[i:], "check") {
			continue
		}
		if (i > 0 && isIdentChar(lower[i-1])) || (i+5 < len(lower) && isIdentChar(lower[i+5])) {
			continue
		}
		j := skipSpace(rawSQL, i+5)
		if j >= len(rawSQL) || rawSQL[j] != '(' {
			continue
		}
		if end := matchParen(rawSQL, j); end > j {
			out = append(out, normalizeSQL(rawSQL[j:end+1]))
			i = end
		}
	}
	slices.Sort(out)
	return out
}

// extractDeferrables normalizes each REFERENCES clause's deferrability so per-FK changes trigger a rebuild.
func extractDeferrables(rawSQL string) []string {
	rawSQL = stripSQLComments(rawSQL)
	start := strings.IndexByte(rawSQL, '(')
	if start < 0 {
		return nil
	}
	end := matchParen(rawSQL, start)
	if end <= start {
		return nil
	}
	var out []string
	for _, clause := range splitTopLevel(rawSQL[start+1 : end]) {
		if ref := extractRefClause(clause); ref != "" {
			out = append(out, ref)
		}
	}
	slices.Sort(out)
	return out
}

func extractRefClause(clause string) string {
	lower := asciiLower(clause)
	var q byte
	for i := 0; i < len(clause); i++ {
		if q = stepQuote(clause[i], q); q != 0 {
			continue
		}
		if !strings.HasPrefix(lower[i:], "references") {
			continue
		}
		if (i > 0 && isIdentChar(lower[i-1])) || (i+10 < len(lower) && isIdentChar(lower[i+10])) {
			continue
		}
		// Keep the referencing column name or FOREIGN KEY(...) prefix so swapping deferrability across FKs is detected.
		head := firstToken(clause)
		if isTableConstraint(head) {
			return normalizeSQL(clause)
		}
		return strings.ToLower(unquoteIdent(head)) + " " + normalizeSQL(clause[i:])
	}
	return ""
}

// asciiLower lowercases ASCII A-Z in place, preserving exact UTF-8 byte offsets.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// stepQuote tracks active single-quote, double-quote, or backtick SQL delimiter state (0 when unquoted).
func stepQuote(c, q byte) byte {
	if q == 0 {
		if c == '\'' || c == '"' || c == '`' {
			return c
		}
		return 0
	}
	if c == q {
		return 0
	}
	return q
}

func extractColumnDefs(rawSQL string) map[string]string {
	rawSQL = stripSQLComments(rawSQL)
	out := map[string]string{}
	start := strings.IndexByte(rawSQL, '(')
	if start < 0 {
		return out
	}
	end := matchParen(rawSQL, start)
	if end <= start {
		return out
	}
	for _, clause := range splitTopLevel(rawSQL[start+1 : end]) {
		clause = strings.TrimSpace(clause)
		if clause == "" {
			continue
		}
		head := firstToken(clause)
		if head == "" || isTableConstraint(head) {
			continue
		}
		out[strings.ToLower(unquoteIdent(head))] = clause
	}
	return out
}

func splitTopLevel(body string) []string {
	var parts []string
	depth, start := 0, 0
	var q byte
	for i := 0; i < len(body); i++ {
		if q = stepQuote(body[i], q); q != 0 {
			continue
		}
		switch body[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, body[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, body[start:])
}

func matchParen(s string, open int) int {
	depth := 0
	var q byte
	for i := open; i < len(s); i++ {
		if q = stepQuote(s[i], q); q != 0 {
			continue
		}
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func skipSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
}

func isIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
}

func firstToken(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if s[0] == '"' || s[0] == '`' || s[0] == '[' {
		closeCh := s[0]
		if closeCh == '[' {
			closeCh = ']'
		}
		if end := strings.IndexByte(s[1:], closeCh); end >= 0 {
			return s[:end+2]
		}
	}
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == '(' {
			return s[:i]
		}
	}
	return s
}

func unquoteIdent(tok string) string {
	if len(tok) >= 2 {
		if (tok[0] == '"' && tok[len(tok)-1] == '"') || (tok[0] == '`' && tok[len(tok)-1] == '`') ||
			(tok[0] == '[' && tok[len(tok)-1] == ']') {
			return tok[1 : len(tok)-1]
		}
	}
	return tok
}

func isTableConstraint(head string) bool {
	switch strings.ToUpper(unquoteIdent(head)) {
	case "PRIMARY", "UNIQUE", "CHECK", "FOREIGN", "CONSTRAINT":
		return true
	}
	return false
}

// extractCollation reads an explicit COLLATE <name> clause from a single column definition outside quotes.
func extractCollation(colDef string) string {
	lower := asciiLower(colDef)
	var q byte
	for i := 0; i < len(colDef); i++ {
		if q = stepQuote(colDef[i], q); q != 0 {
			continue
		}
		if !strings.HasPrefix(lower[i:], "collate") {
			continue
		}
		if (i > 0 && isIdentChar(lower[i-1])) || (i+7 < len(lower) && isIdentChar(lower[i+7])) {
			continue
		}
		j := skipSpace(colDef, i+7)
		if tok := firstToken(colDef[j:]); tok != "" {
			return strings.ToUpper(unquoteIdent(tok))
		}
	}
	return ""
}
