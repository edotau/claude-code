package dbx

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/edotau/claude-code/internal/platform/ansi"
	provdbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/verb"
)

// repeatFlag collects one value per use and never splits on commas, so k=v pairs and pip specs stay whole.
type repeatFlag []string

func (r *repeatFlag) String() string { return strings.Join(*r, " ") }

func (r *repeatFlag) Set(val string) error {
	*r = append(*r, val)
	return nil
}

// sqlFlags is the parsed command line of databricks sql.
type sqlFlags struct {
	opts      provdbx.SQLOpts
	vaultPath string
	format    string
}

func runDbxSQL(ctx context.Context, args []string, streams verb.IO) int {
	f, code := parseDbxSQL(args, streams)
	if code != -1 {
		return code
	}
	reg, acq, err := loadRegistryAndAcquirer(ctx, f.vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks sql", err)
	}
	res, err := provdbx.ExecSQL(ctx, reg, acq, f.opts)
	if err != nil {
		return verb.FailRuntime(streams, "databricks sql", err)
	}
	if f.format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	verb.WriteLine(streams.Out, FormatSQLResult(res, ansi.ThemeFor(streams.Out)))
	return verb.ExitOK
}

func parseDbxSQL(args []string, streams verb.IO) (sqlFlags, int) {
	fs := flag.NewFlagSet("databricks sql", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var f sqlFlags
	var params repeatFlag
	fs.StringVar(&f.opts.Profile, "profile", "", "Databricks workspace profile (default: the only one, else dev)")
	fs.StringVar(&f.opts.Profile, "p", "", "shorthand for --profile")
	file := fs.String("file", "", "read the statement from FILE")
	fs.StringVar(&f.opts.WarehouseID, "warehouse", "", "SQL warehouse id (default: a running serverless or PRO one)")
	fs.Var(&params, "param", "named parameter k=v, referenced as :k (repeatable)")
	fs.IntVar(&f.opts.RowLimit, "limit", 0, "row limit (0 = server default)")
	fs.StringVar(&f.vaultPath, "vault", "", "vault database path")
	fs.StringVar(&f.format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code databricks sql [<query>] [-p|--profile P] [--file F] [--warehouse ID]\n"+
			"       [--param k=v]... [--limit N] [--format text|json]"))
	if code != -1 {
		return f, code
	}
	if code := verb.CheckTextJSON(streams, "databricks sql", nil, f.format); code != -1 {
		return f, code
	}
	var err error
	if f.opts.Statement, err = sqlStatement(pos, *file); err == nil {
		f.opts.Params, err = parseSQLParams(params)
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code databricks sql: %v\n", err)
		return f, verb.ExitUsage
	}
	return f, -1
}

// sqlStatement takes the query from positionals or --file, never both.
func sqlStatement(pos []string, file string) (string, error) {
	if file != "" && len(pos) > 0 {
		return "", fmt.Errorf("pass the query or --file, not both")
	}
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		return string(data), nil
	}
	stmt := strings.TrimSpace(strings.Join(pos, " "))
	if stmt == "" {
		return "", fmt.Errorf("want a query argument or --file")
	}
	return stmt, nil
}

func parseSQLParams(raw []string) ([]provdbx.SQLParam, error) {
	out := make([]provdbx.SQLParam, 0, len(raw))
	for _, kv := range raw {
		name, value, ok := strings.Cut(kv, "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			return nil, fmt.Errorf("invalid --param %q (want k=v)", kv)
		}
		out = append(out, provdbx.SQLParam{Name: name, Value: value})
	}
	return out, nil
}

// FormatSQLResult renders rows as a table; NULL cells print as NULL and an empty result is one line.
func FormatSQLResult(res provdbx.SQLResult, theme ansi.Theme) string {
	if len(res.Rows) == 0 {
		return fmt.Sprintf("(0 rows)  statement_id=%s", res.StatementID)
	}
	rows := make([][]string, 0, len(res.Rows))
	for _, row := range res.Rows {
		cells := make([]string, 0, len(row))
		for _, v := range row {
			if v == nil {
				cells = append(cells, "NULL")
				continue
			}
			cells = append(cells, fmt.Sprint(v))
		}
		rows = append(rows, cells)
	}
	out := ansi.Table{Columns: res.Columns, Rows: rows, Theme: theme}.Render()
	if res.Truncated {
		out += theme.Dim(fmt.Sprintf("(truncated; %d rows shown)", len(res.Rows)))
	}
	return out
}
