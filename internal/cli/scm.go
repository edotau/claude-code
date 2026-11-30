package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/scm"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

var page = helptext.Page{
	Usage: "claude-code worktree <pr|checks|comment> [flags]",
	About: "Pull requests, CI checks and comments for the origin remote: GitHub via gh, " +
		"Bitbucket Data Center via REST (BITBUCKET_URL in vault env, default https://<remote host>; BITBUCKET_TOKEN in vault).",
	Commands: [][2]string{
		{"pr", "list (--state, --author, --limit) | view|diff <id> | create --title"},
		{"checks", "CI for <id>|--sha; --passed shows the audited push head"},
		{"comment", "comment on a PR <id> (--body-file, --reply-to)"},
	},
}

// scmUsage prints the page: stderr and exit 2 when nothing was asked for, stdout and 0 for -h.
func scmUsage(bare bool) int {
	if bare {
		page.Fprint(os.Stderr)
		return 2
	}
	page.Fprint(os.Stdout)
	return 0
}

// cmdScm handles the `worktree pr|checks|comment` subverbs.
func cmdScm(args []string) int {
	if len(args) == 0 || helptext.WantsHelp(args[:1]) {
		return scmUsage(len(args) == 0)
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "pr":
		if len(rest) == 0 {
			return scmUsage(true)
		}
		if helptext.WantsHelp(rest[:1]) {
			worktreePage.Fprint(os.Stdout)
			return 0
		}
		if !scmPRVerbs[rest[0]] {
			return helptext.FailUsage("worktree pr: unknown command %q (list, view, diff, create)", rest[0])
		}
		return dispatch(rest[0], rest[1:])
	case "checks", "comment":
		return dispatch(verb, rest)
	}
	return helptext.FailUsage("worktree: unknown command %q (see claude-code worktree -h)", verb)
}

// scmPRVerbs are the verbs `worktree pr` takes; checks and comment sit beside it.
var scmPRVerbs = map[string]bool{"list": true, "view": true, "diff": true, "create": true}

type opts struct {
	format, state, author, title, bodyFile, base, sha, replyTo *string
	limit                                                      *int
	draft, passed                                              *bool
}

// scmVerb is one worktree PR operation's -h page and the flags it reads; dispatch parses the full set.
type scmVerb struct {
	path, args, about string
	flags             []string
}

var scmVerbs = map[string]scmVerb{
	"list":    {"pr list", "", "List pull requests of the origin remote.", []string{"format", "state", "author", "limit"}},
	"view":    {"pr view", " <id>", "Show one pull request.", []string{"format"}},
	"diff":    {"pr diff", " <id>", "Print a pull request's diff.", nil},
	"create":  {"pr create", " --title <title>", "Open a pull request on the origin remote.", []string{"format", "title", "body-file", "base", "draft"}},
	"checks":  {"checks", " (<id> | --sha <sha> | --passed)", "Show CI results, or the newest locally audited head and its push command.", []string{"format", "sha", "passed"}},
	"comment": {"comment", " <id> --body-file <file>", "Post the file's text as a comment on a PR, or a reply (--reply-to).", []string{"body-file", "reply-to"}},
}

// verbUsage points fs's -h at the verb's page, listing only the flags it reads.
func verbUsage(fs *flag.FlagSet, name string) {
	v, ok := scmVerbs[name]
	if !ok {
		return
	}
	shown := helptext.NewFlagSet(fs.Name(), helptext.Page{})
	for _, n := range v.flags {
		f := fs.Lookup(n)
		shown.Var(f.Value, n, f.Usage)
	}
	p := helptext.Page{Usage: "claude-code worktree " + v.path + v.args + " [flags]", About: v.about, Flags: shown}
	fs.Usage = func() { p.Fprint(fs.Output()) }
}

func newFlags(name string) (*flag.FlagSet, *opts) {
	fs := helptext.NewFlagSet("worktree "+name, helptext.Page{Usage: "claude-code worktree " + name + " [flags]"})
	o := &opts{format: helptext.FormatFlag(fs)}
	o.state = fs.String("state", "open", "list: open|merged|all")
	o.author = fs.String("author", "", "list: author, or @me")
	o.limit = fs.Int("limit", 30, "list: maximum rows")
	o.title = fs.String("title", "", "create: PR title")
	o.bodyFile = fs.String("body-file", "", "create, comment: file holding the body")
	o.base = fs.String("base", "", "create: target branch (default: repo default)")
	o.draft = fs.Bool("draft", false, "create: open as a draft")
	o.sha = fs.String("sha", "", "checks: commit instead of a PR")
	o.passed = fs.Bool("passed", false, "checks: show the newest passed audit head, waiting commits and CI")
	o.replyTo = fs.String("reply-to", "", "comment: parent comment id")
	verbUsage(fs, name)
	return fs, o
}

func dispatch(name string, args []string) int {
	fs, o := newFlags(name)
	pos, err := helptext.ParseArgs(fs, args)
	if err != nil {
		return helptext.ExitCode(err)
	}
	if err := helptext.CheckFormat(*o.format); err != nil {
		return helptext.BadFormat("worktree", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if msg := checkArgs(name, pos, o); msg != "" {
		return helptext.FailUsage("worktree %s: %s", name, msg)
	}
	label := "worktree " + scmVerbs[name].path
	if name == "checks" && *o.passed {
		if err := runPassedChecks(ctx, *o.format == helptext.JSON); err != nil {
			return helptext.Fail("%s: %v", label, err)
		}
		return 0
	}
	h, err := scm.Open(ctx)
	if err != nil {
		return helptext.Fail("%s: %v", label, err)
	}
	if err := runVerb(ctx, h, name, pos, o); err != nil {
		return helptext.Fail("%s: %v", label, err)
	}
	return 0
}

// checkArgs validates positionals and required flags before any host is opened.
func checkArgs(name string, pos []string, o *opts) string {
	switch name {
	case "list":
		if !slices.Contains([]string{"open", "merged", "all"}, *o.state) {
			return "--state wants open, merged or all"
		}
	case "view", "diff", "comment":
		return checkPRArgs(name, pos, *o.bodyFile)
	case "create":
		if *o.title == "" {
			return "--title is required"
		}
	case "checks":
		return o.checkChecksArgs(pos)
	default:
		return "unknown command"
	}
	return ""
}

func (o *opts) checkChecksArgs(pos []string) string {
	if o.passed == nil || !*o.passed {
		return checkChecksArgs(pos, *o.sha)
	}
	if len(pos) != 0 || *o.sha != "" {
		return "--passed cannot be combined with a PR id or --sha"
	}
	return ""
}

// checkChecksArgs wants exactly one of a PR id or --sha.
func checkChecksArgs(pos []string, sha string) string {
	if len(pos) > 1 || (len(pos) == 0) == (sha == "") {
		return "want one PR id or --sha"
	}
	return ""
}

// checkPRArgs wants exactly one PR id, and --body-file for comment.
func checkPRArgs(name string, pos []string, bodyFile string) string {
	if len(pos) != 1 {
		return "want exactly one PR id"
	}
	if name == "comment" && bodyFile == "" {
		return "--body-file is required"
	}
	return ""
}

func readBody(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	return string(b), err
}

func runVerb(ctx context.Context, h scm.Host, name string, pos []string, o *opts) error {
	json := *o.format == helptext.JSON
	switch name {
	case "list":
		prs, err := h.List(ctx, scm.ListOpts{State: *o.state, Author: *o.author, Limit: *o.limit})
		return emit(json, prs, err, func() {
			for _, p := range prs {
				fmt.Printf("#%s\t%s\t%s\t%s->%s\t%s\n", p.ID, p.State, p.Author, p.Source, p.Target, p.Title)
			}
		})
	case "view":
		p, err := h.View(ctx, pos[0])
		return emit(json, p, err, func() { fmt.Printf("#%s %s [%s] %s->%s\n%s\n", p.ID, p.Title, p.State, p.Source, p.Target, p.URL) })
	case "diff":
		d, err := h.Diff(ctx, pos[0])
		if err == nil {
			fmt.Print(d)
		}
		return err
	case "create":
		return runCreate(ctx, h, json, o)
	case "checks":
		return runChecks(ctx, h, json, pos, *o.sha)
	}
	return runComment(ctx, h, pos[0], o)
}

func runCreate(ctx context.Context, h scm.Host, json bool, o *opts) error {
	body, err := readBody(*o.bodyFile)
	if err != nil {
		return err
	}
	p, err := h.Create(ctx, scm.CreateOpts{Title: *o.title, Body: body, Base: *o.base, Draft: *o.draft})
	return emit(json, p, err, func() { fmt.Println(p.URL) })
}

func runChecks(ctx context.Context, h scm.Host, json bool, pos []string, sha string) error {
	id := ""
	if len(pos) == 1 {
		id = pos[0]
	}
	cs, err := h.Checks(ctx, id, sha)
	return emit(json, cs, err, func() {
		for _, c := range cs {
			fmt.Printf("%s\t%s\t%s\n", c.State, c.Name, c.URL)
		}
	})
}

// passedChecks keeps the local audit and CI as independent, advisory sources.
type passedChecks struct {
	Repo    string      `json:"repo,omitempty"`
	SHA     string      `json:"sha,omitempty"`
	Log     string      `json:"log,omitempty"`
	Branch  string      `json:"branch,omitempty"`
	Push    string      `json:"push,omitempty"`
	Waiting []string    `json:"waiting"`
	Notes   []string    `json:"notes"`
	Run     string      `json:"run,omitempty"`
	CISHA   string      `json:"ci_sha,omitempty"`
	CI      []scm.Check `json:"ci"`
	CINote  string      `json:"ci_note,omitempty"`
}

func runPassedChecks(ctx context.Context, asJSON bool) error {
	r := passedChecks{Waiting: []string{}, Notes: []string{}, CI: []scm.Check{}}
	r.readPassedAudit()
	if r.SHA == "" {
		r.Notes = append(r.Notes, "no passed audit head recorded for this repo")
		r.Run = "claude-code " + worktree.AuditArg
	} else {
		r.readPassedGit(ctx)
	}
	r.readPassedCI(ctx)
	return emit(asJSON, r, nil, r.print)
}

// Read the worker's atomic snapshot only: no database, spool import or queue mutation.
func (r *passedChecks) readPassedAudit() {
	repo, err := worktree.ResolveRepo(".")
	if err != nil {
		r.Notes = append(r.Notes, "local audit unavailable: "+err.Error())
		return
	}
	r.Repo = repo.Main
	data, err := os.ReadFile(filepath.Join(worktree.AuditDir(), "verdicts.json"))
	if os.IsNotExist(err) {
		return
	}
	var rows []worktree.AuditRow
	if err == nil {
		err = json.Unmarshal(data, &rows)
	}
	if err != nil {
		r.Notes = append(r.Notes, "local audit unavailable: "+err.Error())
		return
	}
	r.SHA = worktree.PassedHead(rows, repo.Main)
	r.Log = passedAuditLog(rows, repo.Main, r.SHA)
}

func passedAuditLog(rows []worktree.AuditRow, repo, head string) string {
	var log string
	var ended int64
	for _, row := range rows {
		if row.Repo == repo && row.RunHead == head && row.Kind == "" &&
			row.State == worktree.AuditDone && row.Code == 0 && row.Ended >= ended {
			log, ended = row.Log, row.Ended
		}
	}
	return log
}

func (r *passedChecks) readPassedGit(ctx context.Context) {
	waiting, err := proc.RunGit(ctx, "", "rev-list", r.SHA+"..HEAD")
	if err != nil {
		r.Notes = append(r.Notes, "waiting commits unavailable: "+err.Error())
	} else {
		r.Waiting = strings.Fields(waiting)
	}
	branch, err := proc.RunGit(ctx, "", "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		r.Notes = append(r.Notes, "push command unavailable: HEAD has no branch: "+err.Error())
		return
	}
	r.Branch = strings.TrimSpace(branch)
	r.Push = textutil.ShellJoin([]string{"git", "push", "origin", r.SHA + ":" + r.Branch})
	r.checkPassedOrigin(ctx)
}

// Compare the local origin tracking ref without fetching or updating any refs.
func (r *passedChecks) checkPassedOrigin(ctx context.Context) {
	ref := "refs/remotes/origin/" + r.Branch
	origin, err := proc.RunGit(ctx, "", "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		r.Notes = append(r.Notes, "origin head unavailable locally: "+ref+" (no fetch performed)")
		return
	}
	origin = strings.TrimSpace(origin)
	if origin == r.SHA {
		return
	}
	base, err := proc.RunGit(ctx, "", "merge-base", r.SHA, origin)
	if err != nil {
		r.Notes = append(r.Notes, "origin comparison unavailable: "+err.Error())
		return
	}
	switch strings.TrimSpace(base) {
	case r.SHA:
		r.Notes = append(r.Notes, "passed head is older than origin/"+r.Branch+" (local tracking head "+origin+")")
	case origin:
		return
	default:
		r.Notes = append(r.Notes, "passed head and origin/"+r.Branch+" have diverged (local tracking head "+origin+")")
	}
	r.Run = "claude-code " + worktree.AuditArg
}

func (r *passedChecks) readPassedCI(ctx context.Context) {
	r.CISHA = r.SHA
	if r.CISHA == "" {
		sha, err := proc.RunGit(ctx, "", "rev-parse", "HEAD")
		if err != nil {
			r.CINote = "CI unavailable: " + err.Error()
			return
		}
		r.CISHA = strings.TrimSpace(sha)
	}
	h, err := scm.Open(ctx)
	if err == nil {
		r.CI, err = h.Checks(ctx, "", r.CISHA)
	}
	if err != nil {
		r.CINote = "CI unavailable: " + err.Error()
	} else if len(r.CI) == 0 {
		r.CINote = "no CI results recorded"
	}
}

func (r passedChecks) print() {
	if r.SHA != "" {
		fmt.Printf("passed head: %s\naudit log: %s\n", r.SHA, r.Log)
	}
	if r.Push != "" {
		fmt.Println(r.Push)
	}
	for _, note := range r.Notes {
		fmt.Println(note)
	}
	if len(r.Waiting) != 0 {
		fmt.Println("waiting for the next run:")
		for _, sha := range r.Waiting {
			fmt.Println("  " + sha)
		}
	}
	if r.Run != "" {
		fmt.Println("start queued run: " + r.Run)
		fmt.Println("worktree land enqueues new runs; the worker command drains pending runs only")
	}
	fmt.Printf("CI (%s):\n", r.CISHA)
	if r.CINote != "" {
		fmt.Println(r.CINote)
	}
	for _, c := range r.CI {
		fmt.Printf("%s\t%s\t%s\n", c.State, c.Name, c.URL)
	}
}

func runComment(ctx context.Context, h scm.Host, id string, o *opts) error {
	body, err := readBody(*o.bodyFile)
	if err != nil {
		return err
	}
	if strings.TrimSpace(body) == "" {
		return fmt.Errorf("--body-file %s is empty", *o.bodyFile)
	}
	return h.Comment(ctx, id, body, *o.replyTo)
}

// emit prints v as JSON or runs the text printer; a host error passes through.
func emit(asJSON bool, v any, err error, text func()) error {
	if err != nil {
		return err
	}
	if !asJSON {
		text()
		return nil
	}
	return helptext.WriteJSON(os.Stdout, v)
}

// scmSpec is the `worktree pr|checks|comment` completion spec.
func scmSpec() *helptext.Node {
	leaf := func(flags ...helptext.Flag) *helptext.Node {
		return &helptext.Node{Flags: append(flags, helptext.CompletionFormatFlag())}
	}
	return &helptext.Node{Sub: map[string]*helptext.Node{
		"pr": {Sub: map[string]*helptext.Node{
			"list":   leaf(helptext.Plain("state"), helptext.Plain("author"), helptext.Plain("limit")),
			"view":   leaf(),
			"diff":   {},
			"create": leaf(helptext.Plain("title"), helptext.Plain("body-file"), helptext.Plain("base"), helptext.BoolFlag("draft")),
		}},
		"checks":  leaf(helptext.Plain("sha"), helptext.BoolFlag("passed")),
		"comment": {Flags: []helptext.Flag{helptext.Plain("body-file"), helptext.Plain("reply-to")}},
	}}
}
