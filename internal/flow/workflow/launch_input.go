package workflow

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/observe/budget"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/logx"
	"github.com/edotau/claude-code/internal/store/statefile"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

var dispatchClock struct {
	sync.Mutex
	last time.Time
}

func dispatchID(agent route.AgentID) ids.DispatchID {
	dispatchClock.Lock()
	defer dispatchClock.Unlock()
	now := time.Now().UTC().Truncate(time.Millisecond)
	if !now.After(dispatchClock.last) {
		now = dispatchClock.last.Add(time.Millisecond)
	}
	dispatchClock.last = now
	return ids.DispatchID(now.Format("20060102T150405.000") + "-" + string(agent))
}

func (r *execution) launchSpec(ctx context.Context, st skilldoc.Stage, item *Slice) (subagents.LaunchSpec, error) {
	spec := r.base
	input, err := r.stageInput(st)
	if err != nil {
		return spec, err
	}
	if err := r.validateSchema(r.doc.Dir, st.Input, map[string]any(input)); err != nil {
		return spec, fmt.Errorf("stage input: %w", err)
	}
	owns, err := r.resolveOwns(st)
	if err != nil {
		return spec, err
	}
	if err := r.validateOwns(owns); err != nil {
		return spec, err
	}
	overlay := mergeOverlay(r.doc.Front.Route, st.Route)
	caps := r.applyPoolTier(st, &overlay, &spec)
	if entry, ok := r.resolveRoster(st, overlay, spec); ok {
		applyRosterOverlay(entry, &overlay, &st, &spec)
		if spec.AgentType == "" {
			spec.AgentType = strings.TrimSpace(entry.Name)
		}
	}
	spec.Route, err = r.resolveRoute(ctx, overlay)
	if err != nil {
		return spec, err
	}
	caps.ApplyToSpec(&spec)
	spec.AgentType = cmp.Or(strings.TrimSpace(st.AgentType), spec.AgentType, string(spec.Route.Agent))
	spec.Trace = stageTrace(spec.Trace, st.Key, item)
	r.logRoute(ctx, st.Key, spec)
	spec.Limits = reportLimits(st.Limits)
	spec.Tools = spec.Tools || len(st.Uses) > 0 || len(owns) > 0 || len(r.doc.Front.Uses) > 0
	spec.Prompt, err = r.renderStage(ctx, st, input)
	if err != nil {
		return spec, err
	}
	if r.autoMemoryEnabled(st) {
		spec.SystemPrompt = r.injectAutoMemory(ctx, st, owns, spec.SystemPrompt)
	}
	return r.outputContract(st, spec, owns)
}

func (r *execution) autoMemoryEnabled(st skilldoc.Stage) bool {
	return r.engine.AutoMemory || st.AutoMemory
}

func (r *execution) injectAutoMemory(ctx context.Context, st skilldoc.Stage, owns []string, sys string) string {
	store := MemoryFromContext(ctx)
	if store == nil {
		return sys
	}
	res, err := store.Recall(ctx, memo.RecallRequest{
		Query:       st.Key + " " + st.Prose,
		SessionID:   r.sessionID,
		ActivePaths: owns,
		Limit:       5,
		MaxTokens:   800,
	})
	if err != nil || len(res.Hits) == 0 {
		return sys
	}
	var b strings.Builder
	b.WriteString(sys)
	b.WriteString("\nRecalled memory:\n")
	for _, h := range res.Hits {
		fmt.Fprintf(&b, "- [%s] %s\n", h.Name, strings.TrimSpace(h.Snippet))
	}
	return b.String()
}

func (r *execution) recordStageMemory(ctx context.Context, st skilldoc.Stage, result StageReport) {
	if !r.autoMemoryEnabled(st) {
		return
	}
	ws := WorkingMemoryFromContext(ctx)
	if ws == nil || result.Output == nil {
		return
	}
	raw, err := json.Marshal(result.Output)
	if err != nil || len(raw) == 0 {
		return
	}
	body := string(raw)
	if len(body) > 600 {
		body = body[:600] + "..."
	}
	_ = ws.Remember(ctx, r.sessionID, memo.Entry{
		Title: fmt.Sprintf("stage:%s", st.Key),
		Body:  body,
		Path:  strings.Join(append(r.path, st.Key), "/"),
		Kind:  memo.EntryNote,
	})
}

func (r *execution) outputContract(st skilldoc.Stage, spec subagents.LaunchSpec, owns []string) (subagents.LaunchSpec, error) {
	contract := map[string]any{"performer": st.Performer, "read_only": st.ReadOnly, "owns": owns, "repo_root": r.root,
		"uses": append(append([]string{}, r.doc.Front.Uses...), st.Uses...), "context": st.Context, "material": st.Material, "rubric": st.Rubric}
	raw, err := json.Marshal(contract)
	if err != nil {
		return spec, err
	}
	spec.SystemPrompt += "\nStage contract: " + string(raw)
	compiled, err := r.compileSchema(r.doc.Dir, st.Output)
	if err != nil {
		return spec, err
	}
	if len(compiled.raw) > 0 {
		spec.OutputSchema = compiled.raw
		spec.Prompt += "\nReturn a JSON object via the typed handback tool, or as the final JSON object. Schema:\n" + string(spec.OutputSchema)
	}
	return spec, nil
}

// applyPoolTier puts the stage's pool tier under its overlay; its capabilities are applied once the route is known.
func (r *execution) applyPoolTier(st skilldoc.Stage, overlay *route.Overlay, spec *subagents.LaunchSpec) AgentCapabilities {
	if r.engine.Pool == nil || st.PoolRole == "" {
		return AgentCapabilities{}
	}
	tier := r.engine.Pool.Tier(st.PoolRole)
	if !tier.Valid() {
		return AgentCapabilities{}
	}
	*overlay = tier.EffectiveOverlay(*overlay)
	if spec.AgentType == "" {
		spec.AgentType = strings.TrimSpace(tier.AgentType)
	}
	return AgentConfigFromTier(st.PoolRole, tier).Capabilities
}

func (r *execution) logRoute(ctx context.Context, stageKey string, spec subagents.LaunchSpec) {
	if r.engine.Logger == nil {
		return
	}
	r.engine.Logger.Component("workflow.router").DispatchAttrs(logx.Dispatch{
		AgentType: spec.AgentType, Agent: string(spec.Route.Agent), Model: spec.Route.DisplayModel(),
		Provider: string(spec.Route.Provider), Profile: string(spec.Route.Profile), Runner: string(spec.Route.Runner),
		ID: string(spec.Trace.Dispatch), Depth: r.depth,
	}).DebugContext(ctx, "resolved stage route", "stage", stageKey)
}

func (r *execution) resolveRoster(st skilldoc.Stage, overlay route.Overlay, base subagents.LaunchSpec) (subagents.RosterEntry, bool) {
	roster := r.engine.Roster
	if len(roster) == 0 && strings.TrimSpace(r.engine.AgentsDir) != "" {
		entries, _ := skilldoc.LoadRoster(strings.TrimSpace(r.engine.AgentsDir))
		roster = subagents.Roster(entries)
	}
	keys := []string{st.AgentType, string(st.Performer), base.AgentType, string(overlay.Agent), string(st.Route.Agent)}
	for _, key := range keys {
		if entry, ok := roster.Lookup(key); ok {
			return entry, true
		}
	}
	return subagents.RosterEntry{}, false
}

func applyRosterOverlay(entry subagents.RosterEntry, overlay *route.Overlay, st *skilldoc.Stage, spec *subagents.LaunchSpec) {
	if spec.AgentType == "" && strings.TrimSpace(entry.Name) != "" {
		spec.AgentType = strings.TrimSpace(entry.Name)
	}
	if overlay.Agent == "" {
		if ag := route.AgentID(strings.ToLower(strings.TrimSpace(entry.Name))); ag.Valid() {
			overlay.Agent = ag
		}
	}
	rosterModel := st.PoolRole == "" && !entry.OmitClaudeMd // a pool tier names its own model or tier
	if overlay.Model == "" && entry.Model != "" && rosterModel && !strings.EqualFold(strings.TrimSpace(entry.Model), "inherit") {
		overlay.Model = route.ModelID(entry.Model)
	}
	if overlay.Provider == "" && entry.Provider != "" {
		overlay.Provider = route.ProviderID(entry.Provider)
	}
	if overlay.Pool == "" && entry.Pool != "" {
		overlay.Pool = route.Pool(entry.Pool)
	}
	st.ReadOnly = st.ReadOnly || entry.ReadOnly
}

func mergeOverlay(base, delta route.Overlay) route.Overlay {
	// Absent selectors inherit only the workflow default, never process environment.
	out := base
	if delta.Agent != "" {
		out.Agent = delta.Agent
	}
	if delta.Provider != "" {
		out.Provider = delta.Provider
	}
	if delta.Profile != "" {
		out.Profile = delta.Profile
	}
	if delta.Model != "" {
		out.Model = delta.Model
	}
	if delta.Runner != "" {
		out.Runner = delta.Runner
	}
	if delta.Tier != "" {
		out.Tier = delta.Tier
	}
	if delta.Effort != "" {
		out.Effort = delta.Effort
	}
	if delta.Pool != "" {
		out.Pool = delta.Pool
	}
	if delta.Fallback != "" {
		out.Fallback = delta.Fallback
	}
	if delta.Direct {
		out.Direct = true
	}
	if len(delta.Env) > 0 {
		out.Env = maps.Clone(base.Env)
		if out.Env == nil {
			out.Env = make(map[string]string, len(delta.Env))
		}
		maps.Copy(out.Env, delta.Env)
	}
	return out
}

func (r *execution) resolveRoute(ctx context.Context, overlay route.Overlay) (route.Resolved, error) {
	if !overlay.Valid() {
		return route.Resolved{}, errors.New("invalid stage route")
	}
	if r.engine.Resolve != nil {
		if overlay.Runner == "" && overlay.Agent != route.AgentOpencode {
			overlay.Runner = route.RunnerPi
		}
		resolved, err := r.engine.Resolve(ctx, overlay)
		if err == nil && !resolved.Valid() {
			err = errors.New("route resolver returned an incomplete route")
		}
		return resolved, err
	}
	resolved := r.base.Route
	if !resolved.Valid() {
		return resolved, errors.New("stage requires an explicit resolved launch route or resolver")
	}
	return resolved, matchRoute(overlay, resolved)
}

func matchRoute(overlay route.Overlay, resolved route.Resolved) error {
	switch {
	case len(overlay.Env) > 0:
		return errors.New("route env needs a resolver")
	case overlay.Pool != "":
		return errors.New("route pool needs a resolver")
	case overlay.Fallback != "":
		return errors.New("route fallback needs a resolver")
	}
	checks := []struct {
		name string
		want string
		got  string
	}{
		{"agent", string(overlay.Agent), string(resolved.Agent)},
		{"provider", string(overlay.Provider), string(resolved.Provider)},
		{"profile", string(overlay.Profile), string(resolved.Profile)},
		{"model", string(overlay.Model), string(resolved.Model)},
		{"runner", string(overlay.Runner), string(resolved.Runner)},
		{"tier", string(overlay.Tier), string(resolved.Tier)},
		{"effort", string(overlay.Effort), string(resolved.Effort)},
	}
	for _, c := range checks {
		if c.want != "" && c.got != c.want {
			return fmt.Errorf("stage route %s differs from launch route; inject a resolver", c.name)
		}
	}
	if overlay.Direct && !resolved.Direct {
		return errors.New("stage route direct differs from launch route; inject a resolver")
	}
	return nil
}

func (r *execution) stageInput(st skilldoc.Stage) (Vars, error) {
	input := maps.Clone(r.inputs)
	for name, ref := range st.InputFrom {
		if strings.HasPrefix(ref, "file(") && strings.HasSuffix(ref, ")") {
			path, err := expand(strings.TrimSuffix(strings.TrimPrefix(ref, "file("), ")"), r.inputs)
			if err != nil {
				return nil, err
			}
			if value, ok := r.inputs[path].(string); ok {
				path = value
			}
			if err := localPath(path); err != nil {
				return nil, err
			}
			target := filepath.Join(r.base.Workdir, path)
			if err := contained(r.base.Workdir, target); err != nil {
				return nil, err
			}
			raw, err := os.ReadFile(target)
			if err != nil {
				return nil, err
			}
			input[name] = string(raw)
			continue
		}
		value, ok := r.scope.Lookup(strings.Split(ref, "."))
		if !ok {
			return nil, fmt.Errorf("stage %s: missing input %s", st.Key, ref)
		}
		input[name] = value
	}
	return input, nil
}

func (r *execution) renderStage(ctx context.Context, st skilldoc.Stage, input Vars) (string, error) {
	if st.TemplateBy != "" && r.engine.Template != nil {
		path, err := r.engine.Template(ctx, st, input)
		if err != nil {
			return "", err
		}
		st.Template = path
	}
	return r.render(st, input)
}

func (r *execution) render(st skilldoc.Stage, input Vars) (string, error) {
	source, err := r.templateSource(st)
	if err != nil {
		return "", err
	}
	source, err = expand(source, input)
	if err != nil {
		return "", err
	}
	tmpl, err := template.New(st.Key).Option("missingkey=error").Parse(source)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	if err := tmpl.Execute(&out, input); err != nil {
		return "", err
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	return out.String() + "\nInputs:\n" + string(raw), nil
}

func (r *execution) templateSource(st skilldoc.Stage) (string, error) {
	source := st.Prose
	if st.TemplateBy != "" && st.Template == "" {
		return "", fmt.Errorf("template_by %q requires a resolved stage template", st.TemplateBy)
	}
	if st.Template != "" {
		if err := localPath(st.Template); err != nil {
			return "", err
		}
		path := filepath.Join(r.doc.Dir, st.Template)
		if err := contained(r.doc.Dir, path); err != nil {
			return "", err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		source = string(raw)
	}
	return source, nil
}

func expand(text string, vars Vars) (string, error) {
	for start := strings.Index(text, "${"); start >= 0; start = strings.Index(text, "${") {
		end := strings.IndexByte(text[start:], '}')
		if end < 0 {
			return "", errors.New("unclosed substitution")
		}
		end += start
		key := text[start+2 : end]
		value, ok := vars[key]
		if !ok {
			return "", fmt.Errorf("missing substitution %s", key)
		}
		replacement := fmt.Sprint(value)
		if strings.Contains(replacement, "${") {
			return "", fmt.Errorf("recursive substitution %s", key)
		}
		text = text[:start] + replacement + text[end+1:]
	}
	return text, nil
}

func (r *execution) resolveOwns(st skilldoc.Stage) ([]string, error) {
	out := make([]string, len(st.Owns))
	for i, own := range st.Owns {
		path, err := expand(own, r.inputs)
		if err != nil {
			return nil, err
		}
		if err := localPath(path); err != nil {
			return nil, err
		}
		out[i] = filepath.ToSlash(filepath.Clean(path))
	}
	return out, nil
}

func (r *execution) validateOwns(owns []string) error {
	manifest := statefile.NewWriterManifest()
	for _, pattern := range r.doc.Front.Writes {
		value, err := expand(pattern, r.inputs)
		if err != nil {
			return err
		}
		if err := localPath(value); err != nil {
			return err
		}
		manifest.Register("workflow", filepath.ToSlash(filepath.Clean(value)))
	}
	for _, own := range owns {
		if err := localPath(own); err != nil {
			return err
		}
		if err := ownedPath(r.root, own); err != nil {
			return err
		}
		if !manifest.Allowed("workflow", own) {
			return fmt.Errorf("owns %q falls outside workflow writes", own)
		}
	}
	return nil
}

func ownedPath(root, own string) error {
	prefix := own
	if i := strings.IndexAny(prefix, "*?["); i >= 0 {
		prefix = filepath.Dir(prefix[:i] + "x")
	}
	if root == "" {
		return errors.New("writing stages require an explicit repository workdir")
	}
	return contained(root, filepath.Join(root, prefix))
}

func localPath(path string) error {
	if path == "" || !filepath.IsLocal(path) {
		return fmt.Errorf("path %q escapes its root", path)
	}
	return nil
}

func contained(root, path string) error {
	inside, err := fsx.Within(root, path)
	if err != nil {
		return err
	}
	if !inside {
		return fmt.Errorf("path escapes root: %s", path)
	}
	return nil
}

// reportLimits copies a stage's limits onto the launch spec as report-only.
func reportLimits(limits skilldoc.LimitList) []meter.Limit {
	if len(limits) == 0 {
		return nil
	}
	out := make([]meter.Limit, len(limits))
	for i, l := range limits {
		l.Action = meter.ActionReport
		out[i] = l
	}
	return out
}

// limitsReached reads each dispatch- or stage-scoped limit against the completion's usage and keeps the exceeded ones.
func limitsReached(limits []meter.Limit, c subagents.Completion) []meter.LimitEval {
	var hit []meter.LimitEval
	for _, l := range limits {
		if l.Scope != meter.ScopeDispatch && l.Scope != meter.ScopeStage {
			continue
		}
		used := budget.Measured(l.Budget, c.Usage, c.Spend)
		if e := l.Eval(used, time.Time{}, c.At); e.Exceeded {
			hit = append(hit, e)
		}
	}
	return hit
}
