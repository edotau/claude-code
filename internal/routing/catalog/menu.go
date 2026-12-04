package catalog

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/routing/databricks/serving"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// opencodeSyncIDs selects unique, losslessly spellable READY chat endpoint ids in deterministic order.
func opencodeSyncIDs(infos []providers.ModelInfo) []string {
	var ids []string
	for _, info := range infos {
		if !info.ReadyChat() ||
			!strings.HasPrefix(info.ID, models.DatabricksPrefix) {
			continue
		}
		id := ID(info.ID)
		if id != "" && models.Wire("databricks-serving", id) == info.ID {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func opencodeSyncMerge(menu []providers.OpencodeModel, ids []string, checks []serving.CheckResult) ([]providers.OpencodeModel, int) {
	failed := make(map[string]bool)
	for _, c := range checks {
		failed[c.ID] = c.Status != "ok"
	}
	next := slices.Clone(menu)
	skipped := 0
	for _, id := range ids {
		if !slices.ContainsFunc(menu, func(m providers.OpencodeModel) bool { return m.ID == id }) {
			if failed[id] {
				skipped++
				continue
			}
			// menuAdd canonicalizes its input, so pass the lossless wire name rather than canonicalizing the id twice.
			next = menuAdd(next, models.Wire("databricks-serving", id), "", nil)
		}
	}
	return next, skipped
}

// DroppedIDs is p's dropped picker ids as catalog ids, so discovery's drops hold for the shared menu too.
func DroppedIDs(p *providers.Provider) (map[string]bool, error) {
	dropped, err := PickerDropped(p)
	out := make(map[string]bool, len(dropped))
	for _, id := range dropped {
		out[ID(id)] = true
	}
	return out, err
}

// withoutDropped splits ids into those to sync and the dropped ones the menu does not hold yet.
func withoutDropped(ids []string, menu []providers.OpencodeModel, dropped map[string]bool) (keep, skipped []string) {
	for _, id := range ids {
		held := slices.ContainsFunc(menu, func(m providers.OpencodeModel) bool { return m.ID == id })
		if dropped[id] && !held {
			skipped = append(skipped, id)
			continue
		}
		keep = append(keep, id)
	}
	return keep, skipped
}

func opencodeSyncVerify(p *providers.Provider, snapshot *serving.Snapshot, ids []string, menu []providers.OpencodeModel, apply bool) error {
	responses := make(map[string]bool, len(menu))
	for _, m := range menu {
		responses[m.ID] = m.Responses
	}
	marked := GatewayIDs(p)
	targets := make([]serving.CheckTarget, 0, len(ids))
	for _, id := range ids {
		if marked[providers.MenuID(models.Wire("databricks-serving", id))] {
			continue // gateway-only: never probed again
		}
		r, exists := responses[id]
		if !exists {
			r = models.ResponsesOnly(id)
		}
		targets = append(targets, serving.CheckTarget{ID: id, Wire: models.Wire("databricks-serving", id), Responses: r})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	checks, err := serving.Probe(ctx, p, targets,
		serving.CheckOptions{ClientRoutes: true, Concurrency: 4, Timeout: 30 * time.Second})
	if err != nil {
		return fmt.Errorf("serving verification did not complete; no discovery/menu writes: %w", err)
	}
	if apply { // a dry run writes no picker state
		if err := recordGatewayChecks(p, checks); err != nil {
			return err
		}
	}
	snapshot.Checks = serving.SanitizeChecks(checks)
	snapshot.CheckedAt = time.Now().UTC()
	return nil
}

// recordGatewayChecks persists the gateway-only verdicts among checks.
func recordGatewayChecks(p *providers.Provider, checks []serving.CheckResult) error {
	for _, c := range checks {
		if gid, ok := serving.GatewayOnly(c.HTTP, c.Error); ok && providers.MenuID(gid) == providers.MenuID(models.Wire("databricks-serving", c.ID)) {
			if err := RecordGateway(p, gid, time.Now()); err != nil {
				return fmt.Errorf("gateway-only verdict for %s not saved: %w", gid, err)
			}
		}
	}
	return nil
}

func defaultMenuLabel(id string) string {
	var words []string
	prevDigits := false
	for w := range strings.SplitSeq(id, "-") {
		digits := w != "" && strings.Trim(w, "0123456789") == ""
		switch {
		case digits && prevDigits: // version runs read as one number: 5-5 → 5.5
			words[len(words)-1] += "." + w
		case menuAcronyms[w]:
			words = append(words, strings.ToUpper(w))
		case w != "":
			words = append(words, strings.ToUpper(w[:1])+w[1:])
		}
		prevDigits = digits
	}
	return strings.Join(words, " ")
}

var menuAcronyms = map[string]bool{"glm": true, "gpt": true, "oss": true, "bge": true, "gte": true}

func menuAdd(menu []providers.OpencodeModel, id, label string, responses *bool) []providers.OpencodeModel {
	id = ID(id)
	out := slices.Clone(menu)
	i := slices.IndexFunc(out, func(m providers.OpencodeModel) bool { return m.ID == id })
	cur := providers.OpencodeModel{ID: id, Responses: models.ResponsesOnly(id)}
	if i >= 0 {
		cur = out[i]
	}
	if label != "" {
		cur.Label = label
	} else if cur.Label == "" {
		cur.Label = defaultMenuLabel(id)
	}
	if responses != nil {
		cur.Responses = *responses
	}
	if i >= 0 {
		out[i] = cur
		return out
	}
	return append(out, cur)
}

// MenuRemove returns menu without id; ok is false when it was not there.
func MenuRemove(menu []providers.OpencodeModel, id string) (out []providers.OpencodeModel, ok bool) {
	id = ID(id)
	out = slices.DeleteFunc(slices.Clone(menu), func(m providers.OpencodeModel) bool { return m.ID == id })
	return out, len(out) != len(menu)
}

// parseMenuImport reads an opencode.json (databricks provider "models") or plain `id[,Label][,responses]` lines.
func parseMenuImport(data []byte) ([]providers.OpencodeModel, error) {
	if t := strings.TrimSpace(string(data)); strings.HasPrefix(t, "{") {
		return parseOpencodeJSON([]byte(t))
	}
	var out []providers.OpencodeModel
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m, err := parseMenuLine(line, n)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("no models in import file")
	}
	return dedupeMenu(out), nil
}

func parseMenuLine(line string, n int) (providers.OpencodeModel, error) {
	f := strings.Split(line, ",")
	for i := range f {
		f[i] = strings.TrimSpace(f[i])
	}
	id := ID(f[0])
	if id == "" {
		return providers.OpencodeModel{}, fmt.Errorf("line %d: empty id", n)
	}
	m := providers.OpencodeModel{ID: id, Responses: models.ResponsesOnly(id)}
	if len(f) > 1 && f[1] != "" && f[1] != "responses" {
		m.Label = f[1]
	}
	if slices.Contains(f[1:], "responses") {
		m.Responses = true
	}
	if m.Label == "" {
		m.Label = defaultMenuLabel(id)
	}
	return m, nil
}

// parseOpencodeJSON takes every databricks provider (V2 `providers` or V1 `provider`) by id or profile name.
func parseOpencodeJSON(data []byte) ([]providers.OpencodeModel, error) {
	type ocProv struct {
		NPM     string `json:"npm"`
		Package string `json:"package"`
		Models  map[string]struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	var doc struct {
		Provider  map[string]ocProv `json:"provider"`
		Providers map[string]ocProv `json:"providers"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("opencode.json: %w", err)
	}
	merged := make(map[string]ocProv, len(doc.Provider)+len(doc.Providers))
	maps.Copy(merged, doc.Provider)
	maps.Copy(merged, doc.Providers)
	var out []providers.OpencodeModel
	profiles := databricksProfileNames()
	for _, pid := range slices.Sorted(maps.Keys(merged)) {
		if !strings.Contains(pid, "databricks") && !namesProfile(pid, profiles) {
			continue
		}
		prov := merged[pid]
		pkg := cmp.Or(strings.TrimPrefix(prov.Package, "aisdk:"), prov.NPM)
		for _, wire := range slices.Sorted(maps.Keys(prov.Models)) {
			id := ID(wire)
			if id == "" {
				return nil, fmt.Errorf("opencode.json: provider %q has a model with an empty id", pid)
			}
			label := strings.TrimSpace(strings.SplitN(prov.Models[wire].Name, " · ", 2)[0])
			if label == "" {
				label = defaultMenuLabel(id)
			}
			out = append(out, providers.OpencodeModel{ID: id, Label: label, Responses: providerResponses(pid, pkg)})
		}
	}
	if len(out) == 0 {
		return nil, errors.New("opencode.json: no databricks provider with a models map")
	}
	return dedupeMenu(out), nil
}

// providerResponses reads the route from the npm package (@ai-sdk/openai is Responses), else the "-gpt" suffix.
func providerResponses(pid, npm string) bool {
	if npm != "" {
		return npm == "@ai-sdk/openai"
	}
	return strings.HasSuffix(pid, "-gpt")
}

// databricksProfileNames are the registry's databricks profiles; a registry that does not load has none.
func databricksProfileNames() []string {
	reg, _ := providers.LoadShared()
	if reg == nil {
		return nil
	}
	return providers.DatabricksProfiles(reg)
}

// namesProfile reports whether a profile appears in pid as whole "-"-delimited words (profiles may contain hyphens).
func namesProfile(pid string, profiles []string) bool {
	seg := "-" + pid + "-"
	return slices.ContainsFunc(profiles, func(p string) bool { return strings.Contains(seg, "-"+p+"-") })
}

func dedupeMenu(in []providers.OpencodeModel) []providers.OpencodeModel {
	var out []providers.OpencodeModel
	for _, m := range in {
		if i := slices.IndexFunc(out, func(o providers.OpencodeModel) bool { return o.ID == m.ID }); i >= 0 {
			out[i] = m
			continue
		}
		out = append(out, m)
	}
	return out
}

// menuChange is one line of an import diff: Op is "+", "-" or "~".
type menuChange struct {
	Op    string                   `json:"op"`
	Model providers.OpencodeModel  `json:"model"`
	Was   *providers.OpencodeModel `json:"was,omitempty"`
}

// diffMenu lists what turns old into next: additions, removals, then label/responses changes.
func diffMenu(old, next []providers.OpencodeModel) []menuChange {
	var out []menuChange
	find := func(l []providers.OpencodeModel, id string) (providers.OpencodeModel, bool) {
		i := slices.IndexFunc(l, func(m providers.OpencodeModel) bool { return m.ID == id })
		if i < 0 {
			return providers.OpencodeModel{}, false
		}
		return l[i], true
	}
	for _, m := range next {
		if _, ok := find(old, m.ID); !ok {
			out = append(out, menuChange{Op: "+", Model: m})
		}
	}
	for _, m := range old {
		if _, ok := find(next, m.ID); !ok {
			out = append(out, menuChange{Op: "-", Model: m})
		}
	}
	for _, m := range next {
		if was, ok := find(old, m.ID); ok && was != m {
			w := was
			out = append(out, menuChange{Op: "~", Model: m, Was: &w})
		}
	}
	return out
}

// menuRow is one `opencode catalog list` line, embedding the unified ModelEntry.
type menuRow struct {
	ModelEntry
	Label      string `json:"label"`
	Responses  bool   `json:"responses"`
	MenuSource string `json:"menu_source"`
}

// MenuRows lists the shared menu; a non-nil p marks each entry ready, not_ready, or unlisted against infos.
func MenuRows(p *providers.Provider, infos []providers.ModelInfo) []menuRow {
	src := "default"
	if providers.OpencodeMenuFromVault() {
		src = "vault"
	}
	live, served := p != nil, byName(infos)
	var cache map[string]serving.CheckResult
	if live {
		cache, _ = LoadCheckCacheFor(p.Name, p.EndpointHost())
	}
	menu := providers.OpencodeMenu()
	rows := make([]menuRow, 0, len(menu))
	for _, m := range menu {
		rows = append(rows, buildMenuRow(p, m, src, live, served, cache, menu))
	}
	return rows
}

func buildMenuRow(p *providers.Provider, m providers.OpencodeModel, menuSrc string, live bool,
	served map[string]providers.ModelInfo, cache map[string]serving.CheckResult, menu []providers.OpencodeModel) menuRow {
	e := ModelEntry{ModelID: m.ID, State: StateUnknown, Source: SourceStatic}
	if live {
		e.Provider, e.Profile, e.Host, e.Auth = providerKind(p), p.Name, p.EndpointHost(), p.Auth.Method()
		e.Wire, _, e.Reason = providers.WireForIn(menu, p, m.ID)
		e.State, e.Source, e.Fresh = StateUnlisted, SourceLive, true
		if info, ok := servedInfo(served, p, m.ID); ok {
			e.State = StateNotReady
			if info.Ready == "" || info.Ready == "READY" {
				e.State = StateReady
			}
			e.Task = info.Task
		}
		e.Valid = e.State == StateReady && (e.Task == "" || e.Task == "llm/v1/chat") && e.Wire != "" && e.Reason == ""
		e.Check = checkCell(cache, m.ID)
	}
	return menuRow{ModelEntry: e, Label: m.Label, Responses: m.Responses, MenuSource: menuSrc}
}

// MenuAddServed is the menu with arg (`id[=Label]`) added; unless force, lookup's workspace listing must serve the id.
func MenuAddServed(arg string, responses, responsesSet, force bool,
	lookup func() (*providers.Provider, []providers.ModelInfo, error)) (id string, next []providers.OpencodeModel, err error) {
	id, label, _ := strings.Cut(arg, "=")
	id = ID(id)
	if id == "" {
		return "", nil, errors.New("empty model id")
	}
	if !force {
		p, infos, err := lookup()
		if err != nil {
			return "", nil, fmt.Errorf("cannot check %s against the workspace (--force skips): %w", id, err)
		}
		info, ok := servedInfo(byName(infos), p, id)
		if !ok {
			return "", nil, fmt.Errorf("%s%s is not served by %s (--force skips the check)", p.ModelPrefix, id, p.Name)
		}
		if !info.ReadyChat() {
			return "", nil, fmt.Errorf("%s%s on %s is not a READY llm/v1/chat endpoint (--force skips the check)", p.ModelPrefix, id, p.Name)
		}
	}
	var r *bool
	if responsesSet {
		r = &responses
	}
	return id, menuAdd(providers.OpencodeMenu(), id, strings.TrimSpace(label), r), nil
}

// MenuImportDiff parses file and returns the menu it describes plus what changes against the current one.
func MenuImportDiff(file string) (next []providers.OpencodeModel, changes []menuChange, err error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, nil, err
	}
	next, err = parseMenuImport(data)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", file, err)
	}
	return next, diffMenu(providers.OpencodeMenu(), next), nil
}

// MenuCheck probes the chosen endpoints of infos and caches the results; cacheErr is a cache write failure only.
func MenuCheck(p *providers.Provider, infos []providers.ModelInfo, ids []string, all bool, timeout time.Duration,
) (results []serving.CheckResult, cacheErr, err error) {
	served := byName(infos)
	var menu []string
	for _, m := range providers.OpencodeMenu() {
		menu = append(menu, m.ID)
	}
	return check(p, targets(ids, all, served, p, menu), serving.CheckOptions{Concurrency: 4, Timeout: timeout})
}

// SyncOptions are `opencode catalog sync`'s switches.
type SyncOptions struct {
	Apply  bool
	Verify bool
}

// SyncPlan is a discovery run merged into the shared menu; nothing is written until Seal and the caller's menu write.
type SyncPlan struct {
	Provider *providers.Provider
	Snapshot serving.Snapshot
	IDs      []string // eligible serving ids
	Menu     []providers.OpencodeModel
	Next     []providers.OpencodeModel
	Skipped  int      // additions dropped because their probe failed
	Dropped  []string // eligible ids left out because `models discover` dropped them
	Changes  []menuChange
	Verified bool
}

// MenuSync merges snapshot's serving models absent from the shared menu; existing order, labels and Responses stay.
func MenuSync(p *providers.Provider, snapshot serving.Snapshot, opts SyncOptions) (SyncPlan, error) {
	ids := opencodeSyncIDs(snapshot.Models)
	menu := providers.OpencodeMenu()
	dropped, err := DroppedIDs(p)
	if err != nil {
		return SyncPlan{}, err
	}
	addable, skippedDropped := withoutDropped(ids, menu, dropped)
	if opts.Verify {
		if err := opencodeSyncVerify(p, &snapshot, addable, menu, opts.Apply); err != nil {
			return SyncPlan{}, err
		}
	}
	next, skipped := opencodeSyncMerge(menu, addable, snapshot.Checks)
	return SyncPlan{Provider: p, Snapshot: snapshot, IDs: ids, Menu: menu, Next: next, Skipped: skipped,
		Dropped: skippedDropped, Changes: diffMenu(menu, next), Verified: opts.Verify}, nil
}

// Seal stores the discovery snapshot in the vault when it is new or freshly verified; sealed is false when skipped.
func (pl SyncPlan) Seal() (sealed bool, err error) {
	return Seal(pl.Provider, pl.Snapshot, pl.Verified)
}
