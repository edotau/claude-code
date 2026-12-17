package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/ctxstore"
	"github.com/edotau/claude-code/internal/tools/web"
	"github.com/edotau/claude-code/internal/verb"
)

// NewCtxVerb returns the agent-facing "ctx" tool verb backed by internal/tools/ctxstore.
func NewCtxVerb() verb.Verb {
	return verb.FromSpec("search, execute and batch commands through the off-context FTS5 store", ctxSpec)
}

var ctxValueFlags = []string{
	"db", "workdir", "session", "format", "path", "depth", "scope", "limit", "offset",
	"lang", "file", "intent", "timeout", "max-bytes", "query", "seq",
}

func ctxSpec() verb.Spec {
	return verb.Spec{
		Name:       "ctx",
		ValueFlags: ctxValueFlags,
		Commands: []verb.Command{
			{Name: "batch", Group: "ACTIONS", Args: "[flags] -- <cmd...>", Summary: "run commands in parallel, index outputs, and filter by RRF queries", Run: runCtxBatch},
			{Name: "exec", Group: "ACTIONS", Args: "[flags] [-- <code...>]", Summary: "run a script, index full output, and return a bounded preview", Run: runCtxExec},
			{Name: "search", Group: "SEARCH", Args: "[flags] \"<query>\"...", Summary: "JIT-index targets and run Porter BM25 + Trigram RRF search", Run: runCtxSearch},
			{Name: "purge", Group: "STATE", Args: "[flags]", Summary: "remove indexed sources and journal rows by scope", Run: runCtxPurge},
			{Name: "resume", Group: "STATE", Args: "[flags]", Summary: "list recent indexed sources and event pointers for compaction recovery", Run: runCtxResume},
			{Name: "stats", Group: "STATE", Args: "[flags]", Summary: "report context byte savings, token estimates, and database size", Run: runCtxStats},
		},
	}
}

func openCLICtxStore(ctx context.Context, dbFlag, workdirFlag string) (*ctxstore.Store, string, error) {
	wd := strings.TrimSpace(workdirFlag)
	if wd == "" {
		wd, _ = os.Getwd()
	}
	st, err := ctxstore.Open(ctx, ctxstore.Options{
		StateDir: paths.StateDir(),
		DBPath:   dbFlag,
		Workdir:  wd,
		FetchURL: func(c context.Context, u string, capBytes int64) (string, error) {
			p, err := web.Fetch(c, nil, u, capBytes)
			if err != nil {
				return "", err
			}
			if p.Title != "" {
				return "# " + p.Title + "\n\n" + p.Content, nil
			}
			return p.Content, nil
		},
	})
	return st, wd, err
}

type ctxSearchFlags struct {
	db      string
	workdir string
	session string
	format  string
	paths   verb.MultiStringFlag
	depth   int
	scope   string
	limit   int
	offset  int
	reverse bool
	delta   bool
}

func runCtxSearch(ctx context.Context, args []string, streams verb.IO) int {
	var sf ctxSearchFlags
	fs := flag.NewFlagSet("ctx search", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&sf.db, "db", "", "context-store sqlite database path")
	fs.StringVar(&sf.workdir, "workdir", "", "working directory scope")
	fs.StringVar(&sf.session, "session", "", "session identifier")
	fs.StringVar(&sf.format, "format", "text", "output format (text|json)")
	fs.Var(&sf.paths, "path", "file, directory, or URL to Just-In-Time index and search (repeatable)")
	fs.IntVar(&sf.depth, "depth", -1, "directory scan depth (-1 = config default)")
	fs.StringVar(&sf.scope, "scope", "", "search scope when --path is omitted (worktree|session|all)")
	fs.IntVar(&sf.limit, "limit", 5, "maximum snippets returned")
	fs.IntVar(&sf.offset, "offset", 0, "result pagination offset")
	fs.BoolVar(&sf.reverse, "reverse", false, "tail-first ordering for logs and traces")
	fs.BoolVar(&sf.delta, "delta", false, "replace unchanged snippets with references in this session")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "\"<query>\"..."))
	if code != -1 {
		return code
	}
	if len(pos) == 0 || (sf.format != "text" && sf.format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "\"<query>\"..."))
		return verb.ExitUsage
	}
	return execCLICtxSearch(ctx, sf, pos, streams)
}

func execCLICtxSearch(ctx context.Context, sf ctxSearchFlags, queries []string, streams verb.IO) int {
	st, wd, err := openCLICtxStore(ctx, sf.db, sf.workdir)
	if err != nil {
		return verb.FailRuntime(streams, "ctx search", err)
	}
	defer func() { _ = st.Close() }()
	var depthPtr *int
	if sf.depth >= 0 {
		d := sf.depth
		depthPtr = &d
	}
	search := st.Search
	if sf.delta {
		search = st.SearchDelta
	}
	res, err := search(ctx, memo.CtxSearchRequest{
		Schema: memo.CtxSchema, Queries: queries, Paths: sf.paths, Depth: depthPtr,
		Scope: memo.CtxScope(strings.TrimSpace(sf.scope)), SessionID: sf.session,
		Worktree: wd, Limit: sf.limit, Offset: sf.offset, Reverse: sf.reverse,
	})
	if err != nil {
		return verb.FailRuntime(streams, "ctx search", err)
	}
	if sf.format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	verb.WriteLine(streams.Out, ctxstore.FormatSearch(res))
	return verb.ExitOK
}

type ctxExecFlags struct {
	db       string
	workdir  string
	session  string
	format   string
	lang     string
	file     string
	intent   string
	timeout  int
	maxBytes int
}

func runCtxExec(ctx context.Context, args []string, streams verb.IO) int {
	var ef ctxExecFlags
	fs := flag.NewFlagSet("ctx exec", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&ef.db, "db", "", "context-store sqlite database path")
	fs.StringVar(&ef.workdir, "workdir", "", "working directory")
	fs.StringVar(&ef.session, "session", "", "session identifier")
	fs.StringVar(&ef.format, "format", "text", "output format (text|json)")
	fs.StringVar(&ef.lang, "lang", "bash", "interpreter (bash|sh|python|javascript|go)")
	fs.StringVar(&ef.file, "file", "", "script file path to execute")
	fs.StringVar(&ef.intent, "intent", "", "short description of what this script extracts")
	fs.IntVar(&ef.timeout, "timeout", 30000, "timeout in milliseconds")
	fs.IntVar(&ef.maxBytes, "max-bytes", 0, "inline preview byte cap (0 = config default)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "[-- <code...>]"))
	if code != -1 {
		return code
	}
	snippet := strings.Join(pos, " ")
	if (snippet == "" && ef.file == "") || (ef.format != "text" && ef.format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "[-- <code...>]"))
		return verb.ExitUsage
	}
	return execCLICtxExec(ctx, ef, snippet, streams)
}

func execCLICtxExec(ctx context.Context, ef ctxExecFlags, snippet string, streams verb.IO) int {
	st, wd, err := openCLICtxStore(ctx, ef.db, ef.workdir)
	if err != nil {
		return verb.FailRuntime(streams, "ctx exec", err)
	}
	defer func() { _ = st.Close() }()
	res, err := st.Execute(ctx, memo.CtxExecRequest{
		Schema: memo.CtxSchema, SessionID: ef.session, Worktree: wd, Language: ef.lang,
		Code: snippet, File: ef.file, Intent: ef.intent, TimeoutMS: ef.timeout, MaxOutputBytes: ef.maxBytes,
	})
	if err != nil {
		return verb.FailRuntime(streams, "ctx exec", err)
	}
	exit := verb.ExitOK
	if !res.OK {
		exit = verb.ExitRuntime
	}
	if ef.format == "json" {
		if jc := verb.WriteJSONExit(streams, res); jc != verb.ExitOK {
			return jc
		}
		return exit
	}
	verb.WriteLine(streams.Out, ctxstore.FormatExec(res))
	return exit
}

func runCtxBatch(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("ctx batch", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	db := fs.String("db", "", "context-store sqlite database path")
	workdir := fs.String("workdir", "", "working directory")
	session := fs.String("session", "", "session identifier")
	format := fs.String("format", "text", "output format (text|json)")
	var queries verb.MultiStringFlag
	fs.Var(&queries, "query", "RRF query to filter combined batch output (repeatable)")
	serial := fs.Bool("serial", false, "run commands sequentially instead of in parallel")
	timeout := fs.Int("timeout", 30000, "per-command timeout in milliseconds")
	maxBytes := fs.Int("max-bytes", 0, "inline preview byte cap when --query is omitted")
	limit := fs.Int("limit", 8, "maximum matched chunks when --query is set")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "-- <cmd...>"))
	if code != -1 {
		return code
	}
	if len(pos) == 0 || (*format != "text" && *format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "-- <cmd...>"))
		return verb.ExitUsage
	}
	st, wd, err := openCLICtxStore(ctx, *db, *workdir)
	if err != nil {
		return verb.FailRuntime(streams, "ctx batch", err)
	}
	defer func() { _ = st.Close() }()
	res, err := st.Batch(ctx, memo.CtxBatchRequest{
		Schema: memo.CtxSchema, SessionID: *session, Worktree: wd, Commands: pos, Queries: queries,
		Serial: *serial, TimeoutMS: *timeout, MaxOutputBytes: *maxBytes, Limit: *limit,
	})
	if err != nil {
		return verb.FailRuntime(streams, "ctx batch", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	verb.WriteLine(streams.Out, ctxstore.FormatBatch(res))
	return verb.ExitOK
}

func runCtxStats(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("ctx stats", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	db := fs.String("db", "", "context-store sqlite database path")
	workdir := fs.String("workdir", "", "working directory")
	session := fs.String("session", "", "session identifier (or 'all' for lifetime totals)")
	reset := fs.Bool("reset", false, "purge current session rows before reporting")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "ctx stats", pos, *format); code != -1 {
		return code
	}
	st, wd, err := openCLICtxStore(ctx, *db, *workdir)
	if err != nil {
		return verb.FailRuntime(streams, "ctx stats", err)
	}
	defer func() { _ = st.Close() }()
	if *reset {
		_, _ = st.Purge(ctx, memo.CtxScopeSession, *session, wd)
	}
	stats, err := st.Stats(ctx, *session, wd)
	if err != nil {
		return verb.FailRuntime(streams, "ctx stats", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, stats)
	}
	verb.WriteLine(streams.Out, ctxstore.FormatStats(stats))
	return verb.ExitOK
}

func runCtxResume(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("ctx resume", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	db := fs.String("db", "", "context-store sqlite database path")
	workdir := fs.String("workdir", "", "working directory")
	session := fs.String("session", "", "session identifier")
	seq := fs.Int64("seq", 0, "inspect a single recorded event by sequence number")
	limit := fs.Int("limit", 5, "recent sources and events to list")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "ctx resume", pos, *format); code != -1 {
		return code
	}
	st, wd, err := openCLICtxStore(ctx, *db, *workdir)
	if err != nil {
		return verb.FailRuntime(streams, "ctx resume", err)
	}
	defer func() { _ = st.Close() }()
	res, err := st.Resume(ctx, *session, wd, *seq, *limit)
	if err != nil {
		return verb.FailRuntime(streams, "ctx resume", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	verb.WriteLine(streams.Out, ctxstore.FormatResume(res))
	return verb.ExitOK
}

func runCtxPurge(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("ctx purge", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	db := fs.String("db", "", "context-store sqlite database path")
	workdir := fs.String("workdir", "", "working directory")
	session := fs.String("session", "", "session identifier")
	scope := fs.String("scope", "session", "purge scope (session|worktree|all)")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	sc := memo.CtxScope(strings.TrimSpace(*scope))
	if code := verb.CheckTextJSON(streams, "ctx purge", pos, *format); code != -1 {
		return code
	}
	if !sc.IsValid() {
		fmt.Fprintf(streams.Err, "claude-code ctx purge: invalid --scope %q (want session|worktree|all)\n", *scope)
		return verb.ExitUsage
	}
	st, wd, err := openCLICtxStore(ctx, *db, *workdir)
	if err != nil {
		return verb.FailRuntime(streams, "ctx purge", err)
	}
	defer func() { _ = st.Close() }()
	res, err := st.Purge(ctx, sc, *session, wd)
	if err != nil {
		return verb.FailRuntime(streams, "ctx purge", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, res)
	}
	fmt.Fprintf(streams.Out, "purged scope=%s  sources=%d  events=%d\n", res.Scope, res.SourcesRemoved, res.EventsRemoved)
	return verb.ExitOK
}
