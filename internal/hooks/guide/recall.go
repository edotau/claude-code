// Package guide implements UserPromptSubmit and PreToolUse instruction recall on top of tools/instruction.
package guide

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/store/statefile"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

// ModuleName identifies the instruction guidance hook module.
const ModuleName = "guide"

// forwarders run one relaying turn (the vendor wrappers) or only scout (Explore): a recall on their brief is wasted.
var forwarders = map[string]bool{"codex": true, "copilot": true, "gemini": true, "opencode": true, "Explore": true}

// loadsCore marks hosts that load every core rule but send no InstructionsLoaded event to say so, as Claude does.
var loadsCore = map[route.AgentID]bool{
	route.AgentCodex: true, route.AgentCopilot: true, route.AgentGemini: true, route.AgentOpencode: true,
}

// promptFloor leaves weak word matches out of every prompt recall when no Jev client judges the hits.
const promptFloor = 7

// pointerChars is how much of a word-matched section a prompt recall shows; the file holds the rest.
const pointerChars = 160

// guideJevTimeout bounds two-stage System One disclosure on interactive UserPromptSubmit calls.
const guideJevTimeout = 400 * time.Millisecond

const (
	blockOpen      = "<system-guidance>\n"
	blockClose     = "\n</system-guidance>"
	blockSeparator = "\n\n---\n\n"
)

// Options configures the instruction guidance recall and path hook handler.
type Options struct {
	StateDir     string
	ConfigDir    string
	DBPath       string
	ManifestPath string
	Manifest     *instruction.Manifest
	MaxBytes     int
	Floor        float64
	Jev          *jev.Client
	Host         route.AgentID
}

type handler struct {
	host         route.AgentID
	stateDir     string
	configDir    string
	dbPath       string
	manifestPath string
	manifest     *instruction.Manifest
	maxBytes     int
	floor        float64
	jev          *jev.Client
}

// New constructs the UserPromptSubmit, PreToolUse, InstructionsLoaded and SubagentStart guidance handler.
func New(opts Options) event.HookHandler {
	stateDir := strings.TrimSpace(opts.StateDir)
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	configDir := strings.TrimSpace(opts.ConfigDir)
	if configDir == "" {
		configDir = paths.ConfigDir()
	}
	floor := cmp.Or(opts.Floor, promptFloor)
	if opts.Floor < 0 {
		floor = 0
	}
	jc := opts.Jev
	if jc == nil {
		jc = openGuideJev(stateDir)
	}
	return &handler{
		host:         opts.Host,
		stateDir:     stateDir,
		configDir:    configDir,
		dbPath:       strings.TrimSpace(opts.DBPath),
		manifestPath: strings.TrimSpace(opts.ManifestPath),
		manifest:     opts.Manifest,
		maxBytes:     max(opts.MaxBytes, 0),
		floor:        floor,
		jev:          jc,
	}
}

func openGuideJev(stateDir string) *jev.Client {
	opt, ok := proc.ReadJevOptIn(stateDir)
	if !ok || !opt.HasModule(ModuleName) {
		return nil
	}
	client, err := jev.NewClient(opt.Endpoint, guideJevTimeout)
	if err != nil {
		return nil
	}
	return client.WithSkip(func() error {
		if _, active, reason := proc.JevGuard(stateDir, ModuleName); !active {
			return errors.New("jev: " + reason)
		}
		return nil
	})
}

func (h *handler) Name() string {
	return ModuleName
}

func (h *handler) Concurrent() bool {
	return true
}

func (h *handler) Events() []event.HookEvent {
	return []event.HookEvent{event.UserPromptSubmit, event.PreToolUse, event.InstructionsLoaded, event.SubagentStart}
}

func sessionKey(in event.HookInput) string {
	return instruction.SessionKey(in.SessionID, in.CWD)
}

func windowKey(in event.HookInput) string {
	return instruction.WindowKey(in.SessionID, in.AgentID, in.CWD)
}

// scope excludes what the window already has and returns its key plus settled PreToolUse paths.
func (h *handler) scope(in event.HookInput, req *instruction.Request) (string, []string) {
	window := windowKey(in)
	exclude, seenPaths := instruction.LoadSeenAndPaths(h.stateDir, window)
	req.Exclude = exclude
	if session := sessionKey(in); session != window {
		loaded := instruction.LoadedIn(h.stateDir, session)
		req.Exclude = append(req.Exclude, loaded...)
		if in.Event == event.SubagentStart && len(loaded) > 0 && statefile.ReadReducers(h.stateDir).Has(statefile.ReducerSubagentDedup) {
			req.Floor = max(req.Floor, h.floor)
		}
	}
	if in.Event == event.UserPromptSubmit {
		req.Floor = h.floor
	}
	return window, seenPaths
}

// record marks what was offered to the window.
func (h *handler) record(window string, ids []instruction.SectionID, paths []string) {
	_ = instruction.RecordSeenScope(h.stateDir, window, ids, paths)
}

// preToolScope filters PreToolUse calls against manifest triggers and seen paths before opening SQLite.
func (h *handler) preToolScope(in event.HookInput, req *instruction.Request) (string, []string, bool) {
	var manifest instruction.Manifest
	if req.Command != "" {
		manifest = h.resolveManifest(in.CWD)
	}
	paths, triggers, err := instruction.ScopeRequest(manifest, strings.TrimSpace(in.CWD), *req)
	if err == nil && len(paths) == 0 && len(triggers) == 0 {
		return "", nil, false
	}
	window, seenPaths := h.scope(in, req)
	var unseenPaths []string
	for _, p := range paths {
		if !slices.Contains(seenPaths, p) {
			unseenPaths = append(unseenPaths, p)
		}
	}
	unseenTrigger := false
	for id := range triggers {
		if !slices.Contains(req.Exclude, id) {
			unseenTrigger = true
			break
		}
	}
	if err == nil && len(unseenPaths) == 0 && !unseenTrigger {
		return window, nil, false
	}
	if len(paths) > 0 {
		req.Paths = unseenPaths
	}
	return window, unseenPaths, true
}

// Handle queries the read-only instruction index and returns matched sections with scores.
func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	allow := event.HookDecision{Action: event.ActionAllow, Module: ModuleName}
	if in.Event == event.InstructionsLoaded {
		return allow, h.recordLoaded(ctx, in)
	}
	if relay := h.relayGuidance(in); relay != "" {
		return withExtraGuidance(allow, relay, h.maxBytes), nil
	}
	preDag := h.preToolDagGuidance(in)
	req, ok := h.buildRequest(in)
	if !ok {
		return withExtraGuidance(allow, preDag, h.maxBytes), nil
	}
	window, unseenPaths, ok := h.resolveWindow(in, &req)
	if !ok {
		return withExtraGuidance(allow, preDag, h.maxBytes), nil
	}
	extra := joinGuideBlocks(h.expandGraphTokens(ctx, in), h.dagGuidance(in, window, req.Exclude), preDag)
	idx, err := h.openIndex(ctx, in.CWD)
	if idx == nil {
		return withExtraGuidance(allow, extra, h.maxBytes), err
	}
	defer func() { _ = idx.Close() }()

	req.Exclude = append(req.Exclude, h.hostCore(ctx, idx, in, window)...)
	res, err := idx.Select(ctx, req)
	if err == nil && in.Event == event.PreToolUse {
		res.Hits = mapped(res.Hits)
	}
	if err == nil && statefile.ReadReducers(h.stateDir).Has(statefile.ReducerSubagentDedup) {
		res.Hits = dropBriefed(in, res.Hits)
	}
	if err != nil || len(res.Hits) == 0 {
		if err == nil && len(unseenPaths) > 0 {
			_ = instruction.RecordSeenScope(h.stateDir, window, nil, unseenPaths)
		}
		return withExtraGuidance(allow, extra, h.maxBytes), err
	}
	promoted := false
	if in.Event == event.UserPromptSubmit && h.jev != nil {
		res.Hits, promoted = filterPromptLexicalHits(ctx, h.jev, semanticTable(h.stateDir), req.Text, res.Hits)
		if len(res.Hits) == 0 {
			return withExtraGuidance(allow, extra, h.maxBytes), nil
		}
	}
	return withExtraGuidance(h.renderDecision(in, window, unseenPaths, res, promoted), extra, h.maxBytes), nil
}

// hostCore records the core tier as loaded in the window and returns it; the window's later tool calls skip it too.
func (h *handler) hostCore(ctx context.Context, idx *instruction.Index, in event.HookInput, window string) []instruction.SectionID {
	if !loadsCore[h.host] {
		return nil
	}
	ids, err := idx.CoreIDs(ctx, in.CWD)
	if err != nil {
		return nil
	}
	_ = instruction.RecordLoaded(h.stateDir, window, ids)
	return ids
}

func joinGuideBlocks(parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return strings.Join(nonEmpty, "\n\n")
}

func withExtraGuidance(dec event.HookDecision, extra string, maxBytes int) event.HookDecision {
	if extra == "" || (maxBytes > 0 && len(extra) > maxBytes) {
		return dec
	}
	if dec.AdditionalContext == "" {
		return event.HookDecision{Action: event.ActionContext, Module: ModuleName, AdditionalContext: extra}
	}
	if maxBytes > 0 && len(dec.AdditionalContext)+2+len(extra) > maxBytes {
		return dec
	}
	dec.AdditionalContext += "\n\n" + extra
	return dec
}

func (h *handler) resolveWindow(in event.HookInput, req *instruction.Request) (string, []string, bool) {
	if in.Event == event.PreToolUse {
		return h.preToolScope(in, req)
	}
	window, _ := h.scope(in, req)
	return window, nil, true
}

func (h *handler) renderDecision(
	in event.HookInput, window string, unseenPaths []string, res instruction.Result, promoted bool,
) event.HookDecision {
	allow := event.HookDecision{Action: event.ActionAllow, Module: ModuleName}
	more := moreLines(res.Capped)
	block, injected := formatBlockWithScores(res.Hits, res.Budget.Bytes-len(more), pointerRule(in, promoted))
	if more != "" && block == "" {
		more = ""
		block, injected = formatBlockWithScores(res.Hits, res.Budget.Bytes, pointerRule(in, promoted))
	}
	if block == "" || len(injected) == 0 {
		return allow
	}
	shown := injected
	if more != "" {
		shown = append(slices.Clone(injected), res.Capped...)
		block = strings.TrimSuffix(block, blockClose) + more + blockClose
	}
	h.record(window, shown, unseenPaths)
	items := make([]string, len(injected))
	for i, id := range injected {
		items[i] = string(id)
	}
	return event.HookDecision{
		Action:            event.ActionContext,
		AdditionalContext: block,
		Module:            ModuleName,
		Items:             items,
	}
}

// mapped keeps the hits a tool call earned by a trigger or an existing path.
func mapped(hits []instruction.Hit) []instruction.Hit {
	return slices.DeleteFunc(hits, func(h instruction.Hit) bool { return h.Reason == "lexical" })
}

// filterCitedInPrompt drops guidance sections whose source path is already cited in the subagent brief.
func filterCitedInPrompt(hits []instruction.Hit, prompt string) []instruction.Hit {
	if strings.TrimSpace(prompt) == "" || len(hits) == 0 {
		return hits
	}
	return slices.DeleteFunc(hits, func(h instruction.Hit) bool {
		src := string(h.Section.Source)
		return src != "" && strings.Contains(prompt, src)
	})
}

// dropBriefed drops what a brief already points at: by source path for a subagent, by indexed section for a prompt.
func dropBriefed(in event.HookInput, hits []instruction.Hit) []instruction.Hit {
	switch in.Event {
	case event.SubagentStart:
		return filterCitedInPrompt(hits, in.Prompt)
	case event.UserPromptSubmit:
		var cited []string
		for _, r := range subagents.BriefText(in.TypedPrompt()).Brief().Recall {
			if r.Kind == subagents.RecallGuidance {
				cited = append(cited, r.Name)
			}
		}
		return slices.DeleteFunc(hits, func(h instruction.Hit) bool { return slices.Contains(cited, string(h.Section.ID)) })
	}
	return hits
}

// openIndex opens the read-only index; a missing index gives nil and no error.
func (h *handler) openIndex(ctx context.Context, cwd string) (*instruction.Index, error) {
	dbPath := h.resolveDBPath()
	if dbPath == "" {
		return nil, nil
	}
	idx, err := instruction.OpenReadOnly(ctx, dbPath, h.resolveManifest(cwd))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return idx, err
}

// recordLoaded marks host-loaded sections as seen; at session_start or compact it also records the core tier (D1=a).
func (h *handler) recordLoaded(ctx context.Context, in event.HookInput) error {
	windowStart := in.LoadReason == "session_start" || in.LoadReason == "compact"
	if strings.TrimSpace(in.FilePath) == "" && !windowStart {
		return nil
	}
	idx, err := h.openIndex(ctx, in.CWD)
	if idx == nil {
		return err
	}
	defer func() { _ = idx.Close() }()
	var ids []instruction.SectionID
	if source, ok := idx.SourceOfIn(in.FilePath, in.CWD); ok {
		loaded, err := idx.SourceSections(ctx, source)
		if err != nil {
			return err
		}
		ids = append(ids, loaded...)
	}
	if windowStart {
		coreIDs, err := idx.CoreIDs(ctx, in.CWD)
		if err != nil {
			return err
		}
		ids = append(ids, coreIDs...)
	}
	if len(ids) == 0 {
		return nil
	}
	return instruction.RecordLoaded(h.stateDir, windowKey(in), ids)
}

// buildRequest maps a hook input to a recall request; false means the event needs no recall.
func (h *handler) buildRequest(in event.HookInput) (instruction.Request, bool) {
	req := instruction.Request{Workdir: strings.TrimSpace(in.CWD)}
	if h.maxBytes > 0 {
		req.Budget = &instruction.Budget{Bytes: h.maxBytes}
	}
	switch in.Event {
	case event.UserPromptSubmit:
		req.For = instruction.ForPrompt
		req.RulesOnly = h.jev == nil
		req.Text = strings.TrimSpace(in.TypedPrompt())
		req.Paths = extractToolPaths(in)
		req.Command = extractToolCommand(in)
	case event.SubagentStart:
		if forwarders[strings.TrimSpace(in.AgentName)] {
			return instruction.Request{}, false
		}
		req.For = instruction.ForBrief
		req.Text = strings.TrimSpace(in.Prompt)
	case event.PreToolUse, "":
		req.Paths = extractToolPaths(in)
		req.Command = extractToolCommand(in)
		if len(req.Paths) == 0 && req.Command == "" {
			return instruction.Request{}, false
		}
		req.For = classifyToolRequest(&req)
	default:
		return instruction.Request{}, false
	}
	if req.Text == "" && len(req.Paths) == 0 && req.Command == "" {
		return instruction.Request{}, false
	}
	if req.For == instruction.ForPrompt && len(req.Paths) == 0 && req.Command == "" &&
		!strings.Contains(req.Text, "/") && !strings.Contains(req.Text, "@") && len(textx.Keywords(req.Text, 1)) == 0 {
		return instruction.Request{}, false
	}
	return req, true
}

func classifyToolRequest(req *instruction.Request) instruction.SelectFor {
	if len(req.Paths) > 0 {
		return instruction.ForPath
	}
	if req.Command != "" {
		if req.Text == "" {
			req.Text = req.Command
		}
		return instruction.ForCommand
	}
	return instruction.ForPrompt
}

func extractToolPaths(in event.HookInput) []string {
	if len(in.ToolInput) == 0 {
		return nil
	}
	out := in.ToolPaths()
	for _, key := range []string{"paths", "files"} {
		out = append(out, extractStringSlice(in.ToolInput[key])...)
	}
	out = append(out, extractEditPaths(in.ToolInput["edits"])...)
	slices.Sort(out)
	return slices.Compact(out)
}

func extractStringSlice(raw any) []string {
	var out []string
	switch items := raw.(type) {
	case []string:
		for _, s := range items {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	case []any:
		for _, item := range items {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
	}
	return out
}

func extractEditPaths(raw any) []string {
	edits, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range edits {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"file_path", "path"} {
			if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

func extractToolCommand(in event.HookInput) string {
	cmd, key := in.ToolCommand()
	if cmd == "" {
		return ""
	}
	if key == "cmd" && !in.IsBash() {
		return ""
	}
	return strings.TrimSpace(cmd)
}

func (h *handler) resolveDBPath() string {
	if h.dbPath != "" {
		return h.dbPath
	}
	if h.stateDir == "" {
		return ""
	}
	primary := filepath.Join(h.stateDir, "instruction", "guidance.db")
	if _, err := os.Stat(primary); err == nil {
		return primary
	}
	legacy := filepath.Join(h.stateDir, "harness", "instruction", "guidance.db")
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return primary
}

func (h *handler) resolveManifest(cwd string) instruction.Manifest {
	if h.manifest != nil {
		return *h.manifest
	}
	m, _ := instruction.ManifestOrDefault(h.manifestCandidates(cwd)...)
	return m
}

func (h *handler) manifestCandidates(cwd string) []string {
	var out []string
	if h.manifestPath != "" {
		out = append(out, h.manifestPath)
	}
	if h.configDir != "" {
		out = append(out, filepath.Join(h.configDir, "rules", "manifest.json"))
	}
	if strings.TrimSpace(cwd) != "" {
		out = append(out, filepath.Join(strings.TrimSpace(cwd), "rules", "manifest.json"))
	}
	return out
}

// pointerRule picks the hits sent as one pointer line: word-only prompt matches and path matches on non-writes.
func pointerRule(in event.HookInput, promoted bool) func(instruction.Hit) bool {
	switch {
	case in.Event == event.UserPromptSubmit && !promoted:
		return func(hit instruction.Hit) bool { return hit.Reason == "lexical" }
	case in.Event == event.PreToolUse && !in.IsWrite():
		return func(hit instruction.Hit) bool { return strings.HasPrefix(hit.Reason, "path") }
	}
	return func(instruction.Hit) bool { return false }
}

// formatBlockWithScores streams matched sections within maxBytes directly into one builder.
func formatBlockWithScores(hits []instruction.Hit, maxBytes int, pointer func(instruction.Hit) bool) (string, []instruction.SectionID) {
	remaining := maxBytes - len(blockOpen) - len(blockClose)
	if remaining <= 0 {
		return "", nil
	}
	var b strings.Builder
	var ids []instruction.SectionID
	var scoreBuf [16]byte
	for _, hit := range hits {
		score := strconv.AppendFloat(scoreBuf[:0], hit.Score, 'f', 2, 64)
		headerLen := len(hit.Section.Source) + len(hit.Section.Title) + len(hit.Reason) + len(score) + 18
		sepBytes := 0
		if len(ids) > 0 {
			sepBytes = len(blockSeparator)
		}
		room := remaining - sepBytes - headerLen
		body := hit.Section.Body
		if pointer(hit) {
			body = "Preview: " + textx.Truncate(collapseSpaceHead(body, pointerChars+1), pointerChars)
			hit.Cut = false
		}
		if len(ids) > 0 && (hit.Cut || len(body) > room) {
			continue
		}
		if body = trimUTF8Prefix(body, max(room, 0)); body == "" {
			continue
		}
		if len(ids) == 0 {
			b.Grow(min(maxBytes, 4096))
			b.WriteString(blockOpen)
		} else {
			b.WriteString(blockSeparator)
		}
		writeHitHeader(&b, hit, score)
		b.WriteString(body)
		ids = append(ids, hit.Section.ID)
		remaining -= sepBytes + headerLen + len(body)
	}
	if len(ids) == 0 {
		return "", nil
	}
	b.WriteString(blockClose)
	return b.String(), ids
}

func writeHitHeader(b *strings.Builder, hit instruction.Hit, score []byte) {
	b.WriteByte('[')
	b.WriteString(string(hit.Section.Source))
	b.WriteString(" § ")
	b.WriteString(hit.Section.Title)
	b.WriteString("] (")
	b.WriteString(hit.Reason)
	b.WriteString(", score=")
	b.Write(score)
	b.WriteString(")\n")
}

// moreLines points at the files whose further sections were left out, one line a file, so they can still be opened.
func moreLines(capped []instruction.SectionID) string {
	count := map[string]int{}
	var order []string
	for _, id := range capped {
		source, _, _ := strings.Cut(string(id), "#")
		if count[source] == 0 {
			order = append(order, source)
		}
		count[source]++
	}
	var b strings.Builder
	for _, source := range order {
		fmt.Fprintf(&b, "\n[%s] +%d sections", source, count[source])
	}
	return b.String()
}

// collapseSpaceHead joins the first words of s with single spaces, stopping once limit runes are written.
func collapseSpaceHead(s string, limit int) string {
	var b strings.Builder
	runes := 0
	pending := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if unicode.IsSpace(r) {
			pending = b.Len() > 0
			continue
		}
		if pending {
			b.WriteByte(' ')
			runes++
			pending = false
		}
		if runes >= limit {
			break
		}
		b.WriteString(s[i-size : i])
		runes++
	}
	return b.String()
}

func trimUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}
