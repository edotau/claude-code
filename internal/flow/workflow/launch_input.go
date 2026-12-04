package workflow

import (
	"bytes"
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
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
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
	if err := validateSchema(r.doc.Dir, st.Input, map[string]any(input)); err != nil {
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
	spec.Route, err = r.resolveRoute(ctx, overlay)
	if err != nil {
		return spec, err
	}
	spec.Trace = stageTrace(spec.Trace, st.Key, item)
	spec.Tools = spec.Tools || len(st.Uses) > 0 || len(owns) > 0 || len(r.doc.Front.Uses) > 0
	spec.Prompt, err = r.renderStage(ctx, st, input)
	if err != nil {
		return spec, err
	}
	return r.outputContract(st, spec, owns)
}

func (r *execution) outputContract(st skilldoc.Stage, spec subagents.LaunchSpec, owns []string) (subagents.LaunchSpec, error) {
	contract := map[string]any{"performer": st.Performer, "read_only": st.ReadOnly, "owns": owns, "repo_root": r.root,
		"uses": append(append([]string{}, r.doc.Front.Uses...), st.Uses...), "context": st.Context, "material": st.Material, "rubric": st.Rubric}
	raw, err := json.Marshal(contract)
	if err != nil {
		return spec, err
	}
	spec.SystemPrompt += "\nStage contract: " + string(raw)
	if err := schemaPath(r.doc.Dir, st.Output); err != nil {
		return spec, err
	}
	schema, err := st.Output.Compile(r.doc.Dir)
	if err != nil {
		return spec, err
	}
	if schema != nil {
		spec.OutputSchema, err = json.Marshal(schema)
		if err != nil {
			return spec, err
		}
		spec.Prompt += "\nReturn a JSON object via the typed handback tool, or as the final JSON object. Schema:\n" + string(spec.OutputSchema)
	}
	return spec, nil
}

func mergeOverlay(base, delta route.Overlay) route.Overlay {
	// Overlay fields are omitempty; absent selectors inherit only the workflow default, never process environment.
	var merged map[string]any
	raw, _ := json.Marshal(base)
	_ = json.Unmarshal(raw, &merged)
	raw, _ = json.Marshal(delta)
	var fields map[string]any
	_ = json.Unmarshal(raw, &fields)
	maps.Copy(merged, fields)
	raw, _ = json.Marshal(merged)
	var out route.Overlay
	_ = json.Unmarshal(raw, &out)
	return out
}

func (r *execution) resolveRoute(ctx context.Context, overlay route.Overlay) (route.Resolved, error) {
	if !overlay.Valid() {
		return route.Resolved{}, errors.New("invalid stage route")
	}
	if r.engine.Resolve != nil {
		if overlay.Runner == "" {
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
	requested, _ := json.Marshal(overlay)
	actual, _ := json.Marshal(resolved)
	var want, got map[string]any
	_ = json.Unmarshal(requested, &want)
	_ = json.Unmarshal(actual, &got)
	for key, value := range want {
		switch key {
		case "env", "pool", "fallback":
			return fmt.Errorf("route %s needs a resolver", key)
		}
		if got[key] != value {
			return fmt.Errorf("stage route %s differs from launch route; inject a resolver", key)
		}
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
