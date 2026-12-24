package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/hooks/remember"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/tools/instruction"
	"github.com/edotau/claude-code/internal/verb"
	"go.yaml.in/yaml/v4"
)

const (
	DispatchIDEnv = subagents.DispatchIDEnv
	bgRecordWait  = 2 * time.Second
)

func readDispatchTask(pos []string, in io.Reader) (string, error) {
	if len(pos) == 1 && pos[0] == "-" {
		raw, err := io.ReadAll(in)
		if err != nil {
			return "", fmt.Errorf("read stdin task: %w", err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	return strings.TrimSpace(strings.Join(pos, " ")), nil
}

// resolveDispatchTask sets the task text from --brief, --context packs and positional text; returns -1 when ok.
func resolveDispatchTask(df *dispatchFlags, pos []string, streams verb.IO) int {
	pos, err := applyTakeover(df, pos)
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	var packNames []string
	if len(df.briefs) == 1 {
		b, err := readBrief(df.briefs[0], streams.In)
		if err != nil {
			fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", err)
			return verb.ExitUsage
		}
		packNames = append(packNames, b.ShellContexts...)
		fillBriefRecall(&b, df.workdir, streams.Err)
		text, err := b.Render()
		if err != nil {
			fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", err)
			return verb.ExitUsage
		}
		df.briefText = text
		if df.role == "" {
			df.role = string(b.Role)
		}
		df.agentType = cmp.Or(strings.TrimSpace(df.agentType), strings.TrimSpace(b.AgentType))
		df.owns = append([]string(nil), b.Owns...)
		if miss := b.Missing(); len(miss) > 0 { // a notice only: R40 never blocks a dispatch on a finding
			fmt.Fprintf(streams.Err, "claude-code agents dispatch: brief is missing: %s (notice only)\n", strings.Join(miss, ", "))
		}
	}
	packNames = append(packNames, df.contexts...)
	task, err := readDispatchTask(pos, streams.In)
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	df.rf.Task = strings.TrimSpace(strings.Join([]string{df.briefText, task}, "\n\n"))
	if f := df.rf.Format; df.rf.Task == "" || (f != "text" && f != "json" && f != dispatchStream) {
		verb.UsageLine(agentsDispatchLine)(streams.Err)
		return verb.ExitUsage
	}
	applyDispatchRoster(df, streams.Err)
	if block := renderShellContexts(context.Background(), df.workdir, packNames, streams.Err); block != "" {
		df.rf.Task += "\n\n" + block
	}
	return -1
}

// renderShellContexts loads and renders named YAML shell-context packs best-effort; warnings never block launch.
func renderShellContexts(ctx context.Context, workdir string, rawNames []string, errw io.Writer) string {
	names := dedupePackNames(rawNames)
	if len(names) == 0 {
		return ""
	}
	dir, err := resolveDispatchWorkdir(workdir)
	if err != nil {
		fmt.Fprintf(errw, "claude-code agents dispatch: shell-context skipped: %v (notice only)\n", err)
		return ""
	}
	packsDir := filepath.Join(paths.ConfigDir(), "contexts")
	var blocks []string
	for _, name := range names {
		pack, err := instruction.LoadShellContext(packsDir, name)
		if err != nil {
			fmt.Fprintf(errw, "claude-code agents dispatch: %v (notice only)\n", err)
			continue
		}
		res, err := pack.Render(ctx, dir, nil)
		for _, w := range res.Warnings {
			fmt.Fprintf(errw, "claude-code agents dispatch: %s (notice only)\n", w)
		}
		if err != nil {
			fmt.Fprintf(errw, "claude-code agents dispatch: %v (notice only)\n", err)
			continue
		}
		if res.Text != "" {
			blocks = append(blocks, fmt.Sprintf("<shell-context name=%q>\n%s\n</shell-context>", res.Name, res.Text))
		}
	}
	return strings.Join(blocks, "\n\n")
}

func dedupePackNames(raw []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, entry := range raw {
		for part := range strings.SplitSeq(entry, ",") {
			name := strings.TrimSpace(part)
			if name != "" && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	return out
}

// Recall index limits: pointers per kind and the width of a pointer's reason.
const (
	briefRecallMax = 3
	briefRecallWhy = 80
)

// fillBriefRecall adds pointers to notes and guidance sections when the brief lists none; a failed lookup is a notice.
func fillBriefRecall(b *subagents.Brief, workdir string, errw io.Writer) {
	if len(b.Recall) > 0 {
		return
	}
	dir, err := resolveDispatchWorkdir(workdir)
	if err != nil {
		fmt.Fprintf(errw, "claude-code agents dispatch: recall skipped: %v (notice only)\n", err)
		return
	}
	notes, err := recallNoteRefs(context.Background(), *b, dir)
	if err != nil {
		fmt.Fprintf(errw, "claude-code agents dispatch: recall notes: %v (notice only)\n", err)
	}
	guide, err := recallGuidanceRefs(context.Background(), *b)
	if err != nil {
		fmt.Fprintf(errw, "claude-code agents dispatch: recall guidance: %v (notice only)\n", err)
	}
	b.Recall = append(notes, guide...)
}

// loadBriefs reads every brief in order, then fills their recall indexes together.
func loadBriefs(pathsList []string, workdir string, streams verb.IO) ([]subagents.Brief, error) {
	briefs := make([]subagents.Brief, 0, len(pathsList))
	stdinUsed := false
	for _, p := range pathsList {
		if p == "-" {
			if stdinUsed {
				return nil, errors.New("--brief - may only be passed once")
			}
			stdinUsed = true
		}
		b, err := readBrief(p, streams.In)
		if err != nil {
			return nil, err
		}
		briefs = append(briefs, b)
	}
	notices := make([]strings.Builder, len(briefs))
	var wg sync.WaitGroup
	for i := range briefs {
		wg.Go(func() { fillBriefRecall(&briefs[i], workdir, &notices[i]) })
	}
	wg.Wait()
	for i, b := range briefs {
		if _, err := io.WriteString(streams.Err, notices[i].String()); err != nil {
			return nil, err
		}
		if _, err := b.Render(); err != nil {
			return nil, fmt.Errorf("--brief %s: %w", pathsList[i], err)
		}
	}
	return briefs, nil
}

// recallNoteRefs points at the notes prompt recall would offer for the brief's goal and owned paths.
func recallNoteRefs(ctx context.Context, b subagents.Brief, workdir string) ([]subagents.RecallRef, error) {
	memDir, dbPath := bank.DefaultPaths()
	opts := remember.Options{MemoryDir: memDir, DBPath: dbPath, StateDir: paths.StateDir()}
	hits, err := remember.BriefNotes(ctx, opts, b.Goal, workdir, b.Owns, briefRecallMax)
	refs := make([]subagents.RecallRef, 0, len(hits))
	for _, h := range hits {
		why := []rune(strings.TrimSpace(h.Description))
		refs = append(refs, subagents.RecallRef{
			Kind: subagents.RecallNote, Name: h.Name, Path: filepath.Join(memDir, filepath.FromSlash(h.Path)),
			Why: string(why[:min(len(why), briefRecallWhy)]),
		})
	}
	return refs, err
}

// recallGuidanceRefs selects the first guidance sections for the brief; it only reads an index that is already built.
func recallGuidanceRefs(ctx context.Context, b subagents.Brief) ([]subagents.RecallRef, error) {
	root, dbPath, manifest, err := instruction.ResolveDefaults("", "", "")
	if err != nil {
		return nil, err
	}
	idx, err := instruction.OpenReadOnly(ctx, dbPath, manifest)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // no index built yet on this machine: install builds it
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = idx.Close() }()
	res, err := idx.Select(ctx, instruction.Request{
		For: instruction.ForBrief, Text: b.Goal, Paths: b.Owns, Workdir: root,
	})
	if err != nil {
		return nil, err
	}
	var refs []subagents.RecallRef
	for _, h := range res.Hits[:min(len(res.Hits), briefRecallMax)] {
		refs = append(refs, subagents.RecallRef{
			Kind: subagents.RecallGuidance, Name: string(h.Section.ID), Path: filepath.Join(root, filepath.FromSlash(string(h.Section.Source))),
		})
	}
	return refs, nil
}

// readBrief decodes a brief strictly so a misspelt key is named instead of dropped; "-" reads the command's stdin.
func readBrief(path string, in io.Reader) (subagents.Brief, error) {
	var b subagents.Brief
	name := path
	if path == "-" {
		name = "stdin"
	} else {
		f, err := os.Open(path)
		if err != nil {
			return b, fmt.Errorf("--brief %s: %w", name, err)
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	dec := yaml.NewDecoder(in)
	dec.KnownFields(true)
	if err := dec.Decode(&b); err != nil {
		return b, fmt.Errorf("--brief %s: %w", name, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return b, fmt.Errorf("--brief %s: want one YAML document", name)
	}
	if b.Role != "" && !b.Role.IsValid() {
		return b, fmt.Errorf("--brief %s: invalid role %q", name, b.Role)
	}
	if b.Schema == 0 {
		b.Schema = subagents.BriefSchema
	}
	return b, nil
}

func resolveDispatchWorkdir(dir string) (string, error) {
	if dir != "" {
		return dir, nil
	}
	return os.Getwd()
}

type bgDispatchReport struct {
	ID        ids.DispatchID `json:"id"`
	Agent     route.AgentID  `json:"agent"`
	AgentType string         `json:"agent_type,omitempty"`
	Model     route.ModelID  `json:"model"`
	Status    string         `json:"status"`
	PID       int            `json:"pid"`
	LogPath   string         `json:"log_path"`
	Detached  bool           `json:"detached,omitempty"`
}

func buildChildDispatchArgs(df dispatchFlags, id ids.DispatchID, workdir string) []string {
	df = askedRoute(df)
	args := []string{"agents", "dispatch", "--dispatch-id", string(id), "--agent", df.agent, "--workdir", workdir}
	pairs := [][2]string{
		{"--provider", df.rf.Provider}, {"--profile", df.rf.Profile}, {"--model", df.rf.Model},
		{"--runner", df.rf.Runner}, {"--tier", df.rf.Tier}, {"--effort", df.rf.Effort},
		{"--pool", df.rf.Pool}, {"--fallback", df.rf.Fallback}, {"--vault", df.rf.VaultPath},
		{"--surface", string(df.rf.Surface)},
		{"--role", df.role}, {"--agent-type", df.agentType}, {"--agents-dir", df.agentsDir},
		{"--parent", cmp.Or(df.parent, os.Getenv(DispatchIDEnv))},
		{"--session", df.session},
		{"--takeover", df.takeover},
		{"--scan-gate", df.scanGate},
	}
	for _, p := range pairs {
		if p[1] != "" {
			args = append(args, p[0], p[1])
		}
	}
	if df.rf.Direct {
		args = append(args, "--direct")
	}
	if df.stream {
		args = append(args, "--stream")
	}
	if df.live {
		args = append(args, "--live")
	}
	if !df.tools {
		args = append(args, "--tools=false")
	}
	if df.timeout > 0 {
		args = append(args, "--timeout", df.timeout.String())
	}
	if df.maxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(df.maxTurns))
	}
	if df.retries != 1 {
		args = append(args, "--retries", strconv.Itoa(df.retries))
	}
	for _, a := range df.abilities {
		v := string(a.Ability)
		if a.Via != "" {
			v += "=" + string(a.Via)
		}
		args = append(args, "--ability", v)
	}
	return append(args, "--", "-")
}

func waitForDispatchRecord(path string, maxWait time.Duration) {
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// dispatchStream is the --format that prints a running dispatch as JSON lines, as review and workflow name it.
const dispatchStream = "stream"

// dispatchStreamLine is the first and the last line of a stream; the lines between are event envelopes.
type dispatchStreamLine struct {
	Schema   int                   `json:"schema"`
	Type     string                `json:"type"`
	ID       ids.DispatchID        `json:"id,omitempty"`
	Status   status.DispatchStatus `json:"status,omitempty"`
	Error    string                `json:"error,omitempty"`
	Dispatch *subagents.Dispatch   `json:"dispatch,omitempty"`
}

// startDispatchStream follows the dispatch's own events file while it runs; the returned func drains and ends it.
func startDispatchStream(
	ctx context.Context, streams verb.IO, df *dispatchFlags, preview dispatchPreview,
) func(dispatchexec.Result) error {
	if df.rf.Format != dispatchStream {
		if verb.StreamEnabled(df.stream) {
			return startHumanDispatchStream(ctx, streams.Err, df, preview)
		}
		return func(dispatchexec.Result) error { return nil }
	}
	if df.dispatchID == "" { // the id names the events file, so it is fixed before the run starts
		df.dispatchID = string(NewDispatchID(preview.Plan.Hops[0].Route.Agent, time.Now()))
	}
	id := ids.DispatchID(df.dispatchID)
	path := dispatchexec.New(DispatchDir(), nil, nil).EventsPath(id)
	enc := json.NewEncoder(streams.Out)
	var initDispatch *subagents.Dispatch
	if len(preview.Plan.Hops) > 0 {
		r := preview.Plan.Hops[0].Route
		initDispatch = &subagents.Dispatch{
			Schema: 2, ID: id, Status: status.DispatchRunning, Route: r,
			AgentType: cmp.Or(strings.TrimSpace(df.agentType), string(r.Agent)),
		}
	}
	writeErr := enc.Encode(dispatchStreamLine{
		Schema: 1, Type: "started", ID: id, Status: status.DispatchRunning, Dispatch: initDispatch,
	})
	followCtx, cancel := context.WithCancel(ctx)
	live := dispatchexec.TailEvents(followCtx, path, dispatchexec.TailOptions{Follow: true})
	printed, done := 0, make(chan struct{})
	go func() {
		defer close(done)
		for env := range live.Chunks() {
			writeErr = errors.Join(writeErr, enc.Encode(env))
			printed++
		}
	}()
	return func(res dispatchexec.Result) error {
		cancel()
		<-done // the follower has stopped, so writeErr and printed are this goroutine's again
		seen := 0
		for env := range dispatchexec.TailEvents(ctx, path, dispatchexec.TailOptions{}).Chunks() {
			if seen++; seen > printed { // events written after the follower's last poll
				writeErr = errors.Join(writeErr, enc.Encode(env))
			}
		}
		c := res.Completion
		return errors.Join(writeErr, enc.Encode(dispatchStreamLine{Schema: 1, Type: "result", ID: res.Record.ID,
			Status: c.Status, Error: c.Error, Dispatch: &res.Record}))
	}
}

func waitViaDaemon(ctx context.Context, want []string, timeout time.Duration) ([]dispatchRow, bool) {
	client := gateway.DaemonDispatchClient(ctx)
	if client == nil {
		return nil, false
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	rows := make([]dispatchRow, len(want))
	var wg sync.WaitGroup
	fallback := false
	var mu sync.Mutex
	for i, raw := range want {
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			snap, err := client.Wait(ctx, ids.DispatchID(id))
			if err != nil {
				if errors.Is(err, daemon.ErrDispatchNotFound) {
					rows[idx] = dispatchRow{ID: id, Status: dispatchNotFound}
					return
				}
				if ctx.Err() != nil {
					rows[idx] = dispatchRow{ID: id, Status: string(status.DispatchRunning), Note: "still running when the wait ended"}
					return
				}
				mu.Lock()
				fallback = true
				mu.Unlock()
				return
			}
			rows[idx] = rowFromSnapshot(id, snap)
		}(i, raw)
	}
	wg.Wait()
	return rows, !fallback
}

func rowFromSnapshot(id string, snap daemon.DetachedSnapshot) dispatchRow {
	st := string(snap.Info.Status)
	if st == "" {
		st = dispatchNotFound
	}
	return dispatchRow{ID: id, Status: st, Note: snap.Info.Error, Dispatch: snap.Dispatch}
}

func cancelViaDaemon(ctx context.Context, timeout time.Duration, row *dispatchRow) bool {
	client := gateway.DaemonDispatchClient(ctx)
	if client == nil {
		return false
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	snap, err := client.Cancel(ctx, ids.DispatchID(row.ID))
	if err != nil {
		return false
	}
	*row = rowFromSnapshot(row.ID, snap)
	note := "canceled via daemon"
	if row.Status != string(status.DispatchCanceled) && row.Status != string(status.DispatchRunning) {
		note = "already ended"
	}
	row.Note = strings.Trim(note+"; "+row.Note, "; ")
	return true
}

func launchViaDaemon(
	id ids.DispatchID, primary route.Hop, workdir string, df dispatchFlags, childArgs []string,
) (bgDispatchReport, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := gateway.DaemonDispatchClient(ctx)
	if client == nil {
		return bgDispatchReport{}, false
	}
	info, err := client.Start(ctx, daemon.DetachedStart{
		ID: id, Agent: primary.Route.Agent, Model: primary.Route.Model,
		Workdir: workdir, Task: df.rf.Task, Args: childArgs,
		Owner: HostSession(), Parent: ids.DispatchID(cmp.Or(df.parent, os.Getenv(DispatchIDEnv))),
	})
	if err != nil {
		return bgDispatchReport{}, false
	}
	return bgDispatchReport{
		ID: info.ID, Agent: primary.Route.Agent, AgentType: cmp.Or(strings.TrimSpace(df.agentType), string(primary.Route.Agent)),
		Model: route.ModelID(primary.Route.DisplayModel()), Status: cmp.Or(string(info.Status), "running"),
		PID: info.PID, LogPath: info.LogPath, Detached: true,
	}, true
}

// askedRoute puts the caller's own route back on a sub-tree dispatch, so the detached child picks its tier again.
func askedRoute(df dispatchFlags) dispatchFlags {
	if df.subtree.Role == "" {
		return df
	}
	w := df.subtree.Worker
	df.agent, df.rf.Runner = string(w.Agent), string(route.RunnerPi)
	df.rf.Provider, df.rf.Profile, df.rf.Model = string(w.Provider), string(w.Profile), string(w.Model)
	df.rf.Tier, df.rf.Effort = string(w.Tier), string(w.Effort)
	return df
}
