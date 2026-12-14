package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/hooks/remember"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
)

const memoryHandoffLine = "claude-code memory handoff list [--repo R] [--all] [--format text|json]\n" +
	"       claude-code memory handoff done <name> [--repo R] [--bank <dir>] [--db <path>]\n" +
	"       claude-code memory handoff targets"

type handoffLoadRow struct {
	Session string `json:"session"`
	Agent   string `json:"agent"`
	Alive   bool   `json:"alive"`
}

type handoffRow struct {
	Repo      string           `json:"repo"`
	Name      string           `json:"name"`
	Status    string           `json:"status"`
	For       string           `json:"for"`
	Continues string           `json:"continues,omitempty"`
	Loads     []handoffLoadRow `json:"loads,omitempty"`
}

func runMemoryHandoff(ctx context.Context, args []string, streams verb.IO) int {
	if len(args) == 0 {
		verb.UsageLine(memoryHandoffLine)(streams.Err)
		return verb.ExitUsage
	}
	switch args[0] {
	case "list":
		return runHandoffList(args[1:], streams)
	case "done":
		return runHandoffDone(ctx, args[1:], streams)
	case "targets":
		return runHandoffTargets(args[1:], streams)
	case "-h", "--help", "help":
		verb.UsageLine(memoryHandoffLine)(streams.Out)
		return verb.ExitOK
	}
	fmt.Fprintf(streams.Err, "claude-code memory handoff: unknown subcommand %q\n", args[0])
	verb.UsageLine(memoryHandoffLine)(streams.Err)
	return verb.ExitUsage
}

func runHandoffTargets(args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("memory handoff targets", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(memoryHandoffLine))
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprintf(streams.Err, "claude-code memory handoff targets: unexpected arguments: %v\n", pos)
		return verb.ExitUsage
	}
	for _, a := range []route.AgentID{route.AgentClaude, route.AgentCodex, route.AgentCopilot, route.AgentGemini, route.AgentOpencode} {
		if a.Valid() {
			fmt.Fprintln(streams.Out, a)
		}
	}
	for _, p := range []route.ProviderID{route.ProviderAIGateway, route.ProviderAnthropic, route.ProviderDatabricks,
		route.ProviderGitHub, route.ProviderGoogle, route.ProviderMagnitude, route.ProviderOpenAI} {
		if p.Valid() {
			fmt.Fprintln(streams.Out, p)
		}
	}
	return verb.ExitOK
}

func handoffDir(repo string) string {
	res := paths.ResolvePlans(paths.RepoRootOrDir(""), "", "", nil)
	if repo != "" && res.PlansSource == paths.SourceDefault {
		return filepath.Join(paths.ConfigDir(), "plans", repo, "handoffs")
	}
	return res.Handoffs
}

func runHandoffList(args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("memory handoff list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var repo, format string
	var all bool
	fs.StringVar(&repo, "repo", "", "repo whose handoffs to list (default: the current repo)")
	fs.BoolVar(&all, "all", false, "list the handoffs of every repo")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(memoryHandoffLine))
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code memory handoff list: unexpected arguments or invalid --format")
		return verb.ExitUsage
	}
	repos := []string{repo}
	if all && paths.ResolvePlans(paths.RepoRootOrDir(""), "", "", nil).PlansSource != paths.SourceDefault {
		repos = []string{""}
	} else if all {
		var err error
		if repos, err = paths.PlanRepos(paths.ConfigDir()); err != nil {
			return verb.FailRuntime(streams, "memory handoff list", err)
		}
	}
	rows := []handoffRow{}
	for _, r := range repos {
		rows = append(rows, readHandoffRows(r, handoffDir(r))...)
	}
	if format == "json" {
		if err := verb.WriteJSON(streams.Out, rows); err != nil {
			return verb.FailRuntime(streams, "memory handoff list", err)
		}
		return verb.ExitOK
	}
	writeHandoffRows(streams.Out, rows, all)
	return verb.ExitOK
}

func readHandoffRows(repo, dir string) []handoffRow {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var rows []handoffRow
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		rows = append(rows, handoffRowOf(repo, strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())), string(raw)))
	}
	return rows
}

func handoffRowOf(repo, name, text string) handoffRow {
	var h memo.HandoffHeader
	h.Parse(text)
	target := string(h.Target.Agent)
	if h.Target.Provider != "" {
		target += " " + string(h.Target.Provider)
	}
	row := handoffRow{Repo: repo, Name: name, Status: string(h.Status), For: target, Continues: h.Continues}
	for _, l := range h.Loads {
		row.Loads = append(row.Loads, handoffLoadRow{Session: l.Session, Agent: string(l.Agent), Alive: remember.LeaseHeld(paths.StateDir(), l, time.Now())})
	}
	return row
}

func writeHandoffRows(w io.Writer, rows []handoffRow, withRepo bool) {
	for _, r := range rows {
		var loads []string
		for _, l := range r.Loads {
			alive := "no"
			if l.Alive {
				alive = "yes"
			}
			loads = append(loads, l.Session+" "+l.Agent+" alive="+alive)
		}
		cols := []string{r.Name, r.Status, "for=" + r.For, "continues=" + cmpDash(r.Continues), "loads=" + cmpDash(strings.Join(loads, ", "))}
		if withRepo {
			cols = slices.Insert(cols, 0, r.Repo)
		}
		fmt.Fprintln(w, strings.Join(cols, "\t"))
	}
}

func cmpDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func runHandoffDone(ctx context.Context, args []string, streams verb.IO) int {
	var bf bankFlags
	fs := newBankFlagSet("memory handoff done", &bf)
	var repo string
	fs.StringVar(&repo, "repo", "", "repo whose handoff to close (default: the current repo)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(memoryHandoffLine))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || strings.ContainsAny(pos[0], "/\\") {
		verb.UsageLine(memoryHandoffLine)(streams.Err)
		return verb.ExitUsage
	}
	path := filepath.Join(handoffDir(repo), strings.TrimSuffix(pos[0], ".md")+".md")
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		fmt.Fprintf(streams.Err, "claude-code memory handoff done: no handoff %q in %s\n", pos[0], filepath.Dir(path))
		return verb.ExitRuntime
	}
	changed, err := setHandoffDone(path)
	if err != nil {
		return verb.FailRuntime(streams, "memory handoff done", err)
	}
	store, err := openBank(ctx, bf.bankDir, bf.dbPath)
	if err != nil {
		return verb.FailRuntime(streams, "memory handoff done", err)
	}
	defer func() { _ = store.Close() }()
	if _, err := store.Reindex(ctx); err != nil {
		return verb.FailRuntime(streams, "memory handoff done", err)
	}
	if !changed {
		fmt.Fprintf(streams.Out, "%s: already done\n", path)
		return verb.ExitOK
	}
	fmt.Fprintf(streams.Out, "%s: done\n", path)
	return verb.ExitOK
}

func setHandoffDone(path string) (bool, error) {
	unlock, ok := fsx.TryLock(path)
	defer unlock()
	if !ok {
		return false, fmt.Errorf("%s is locked by another process", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	out, changed := memo.HandoffHeader{}.WithStatus(string(raw), memo.HandoffDone, "")
	if !changed {
		return false, nil
	}
	mode := os.FileMode(0o600)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	return true, fsx.WriteAtomic(path, []byte(out), mode)
}
