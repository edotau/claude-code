package providers

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/vault"
)

// OverlayDoc returns vault overlay/providers, or fs.ErrNotExist when absent.
func OverlayDoc() ([]byte, error) {
	var doc []byte
	err := vault.View(func(tx *vault.Tx) error {
		raw, ok := tx.Get(vault.Overlay, "providers")
		if !ok {
			return fmt.Errorf("vault overlay/providers: %w", fs.ErrNotExist)
		}
		doc = []byte(raw)
		return nil
	})
	return doc, err
}

// RoutingOverlay is the overlay's routing object, unmerged with defaults.json: a nil field is unset; an error is zero.
func RoutingOverlay() (Routing, error) {
	doc, err := OverlayDoc()
	if errors.Is(err, fs.ErrNotExist) {
		return Routing{}, nil
	}
	if err != nil {
		return Routing{}, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(doc, &top); err != nil {
		return Routing{}, fmt.Errorf("vault overlay/providers: %w", err)
	}
	raw, ok := top["routing"]
	if !ok {
		return Routing{}, nil
	}
	var r Routing
	if err := json.Unmarshal(raw, &r); err != nil {
		return Routing{}, fmt.Errorf("vault overlay/providers: routing: %w", err)
	}
	return r, nil
}

// loadCache holds the merged registry per vault.db stamp; Load hands out clones so callers may mutate freely.
var loadCache = paths.NewStampCache[*Registry]("providers.load")

var registryContent struct {
	sync.Mutex
	doc []byte
	reg *Registry
}

var providerDefaults = sync.OnceValue(assets.ProviderDefaults)

var parseProviderOverlay = func(doc []byte) (*Registry, error) { return Parse(providerDefaults(), doc) }

// Load merges the embedded defaults with the user overlay and validates the result.
func Load() (*Registry, error) {
	reg, err := loadChecked(vault.Path())
	return reg.clone(), err
}

// recheckWindow is how long LoadShared trusts its last stamp check; far below any cross-process write round trip.
const recheckWindow = 2 * time.Millisecond

type checkedRegistry struct {
	path string
	gen  uint64
	at   time.Time
	reg  *Registry
}

// lastChecked is the registry the newest successful stamp check returned; a vault write in this process voids it.
var lastChecked atomic.Pointer[checkedRegistry]

// LoadShared is Load without the deep copy: the cached registry is shared, so callers must only read it.
func LoadShared() (*Registry, error) {
	path := vault.Path()
	if c := lastChecked.Load(); c != nil && c.path == path && c.gen == vault.WriteGen() &&
		time.Since(c.at) < recheckWindow {
		return c.reg, nil
	}
	return loadChecked(path)
}

// The vault generation is read before the load, so a write racing it forces LoadShared to recheck.
func loadChecked(path string) (*Registry, error) {
	gen, at := vault.WriteGen(), time.Now()
	reg, err := loadCache.Get(path, loadRegistry)
	if err == nil {
		lastChecked.Store(&checkedRegistry{path: path, gen: gen, at: at, reg: reg})
	}
	return reg, err
}

// loadRegistry is Load's uncached merge of the vault overlay over the embedded defaults.
func loadRegistry() (*Registry, error) {
	doc, err := OverlayDoc()
	if errors.Is(err, fs.ErrNotExist) {
		doc = nil
	} else if err != nil {
		return nil, err
	}
	registryContent.Lock()
	defer registryContent.Unlock()
	// Compare the exact bytes that will be parsed, without trusting a recent stamp or reading sealed records.
	if registryContent.reg != nil && bytes.Equal(registryContent.doc, doc) {
		return registryContent.reg, nil
	}
	reg, err := parseProviderOverlay(doc)
	if err == nil {
		registryContent.doc, registryContent.reg = doc, reg
	}
	return reg, err
}

// Known errors unless profile is in the registry.
func (r *Registry) Known(profile string) error {
	if r.Providers[profile] == nil {
		return fmt.Errorf("unknown profile %s (see vault ls providers)", profile)
	}
	return nil
}

// clone returns a deep copy of r; nil clones to nil.
func (r *Registry) clone() *Registry {
	if r == nil {
		return nil
	}
	out := *r
	out.Fallback = slices.Clone(r.Fallback)
	out.OpencodePlugins = slices.Clone(r.OpencodePlugins)
	out.order = slices.Clone(r.order)
	out.AgentPlans = cloneMap(r.AgentPlans, slices.Clone[[]Plan])
	out.Providers = cloneMap(r.Providers, (*Provider).clone)
	out.Routing = r.Routing.clone()
	return &out
}

// clone returns a deep copy of p; nil clones to nil.
func (p *Provider) clone() *Provider {
	if p == nil {
		return nil
	}
	out := *p
	out.TokenCommand = slices.Clone(p.TokenCommand)
	out.Routes = maps.Clone(p.Routes)
	out.Models = maps.Clone(p.Models)
	out.Headers = maps.Clone(p.Headers)
	out.Env = maps.Clone(p.Env)
	out.Options.Prices = maps.Clone(p.Options.Prices)
	out.Options.GoogleTools = slices.Clone(p.Options.GoogleTools)
	return &out
}

// clone returns a deep copy of o: every map, slice and pointer it holds is fresh.
func (o Routing) clone() Routing {
	out := o
	out.Weights = maps.Clone(o.Weights)
	out.Cells = cloneMap(o.Cells, maps.Clone[map[string]RouteCell])
	out.ServedAware = clonePtr(o.ServedAware)
	out.ClaudeAnywhere = clonePtr(o.ClaudeAnywhere)
	out.Ladders = cloneMap(o.Ladders, cloneRungs)
	out.Opencode = o.Opencode.clone()
	out.Classifier = slices.Clone(o.Classifier)
	out.Pool = o.Pool
	out.ModelRoutes = cloneMap(o.ModelRoutes, slices.Clone[[]string])
	out.SpendCap = SpendCap{clonePtr(o.SpendCap.SessionUSD), clonePtr(o.SpendCap.DayUSD)}
	return out
}

// cloneRungs copies a ladder's rungs, including each rung's model list.
func cloneRungs(rungs []Rung) []Rung {
	out := slices.Clone(rungs)
	for i := range out {
		out[i].Models = slices.Clone(out[i].Models)
	}
	return out
}

// clone returns a deep copy of o's pointer-to-slice knobs.
func (o OpencodeRouting) clone() OpencodeRouting {
	out := o
	out.Ladder = clonePtrSlice(o.Ladder)
	out.WorkRepoMarkers = clonePtrSlice(o.WorkRepoMarkers)
	out.FreeTiers = clonePtrSlice(o.FreeTiers)
	return out
}

// clonePtrSlice returns a pointer to a copy of *p; nil stays nil, an explicit empty stays explicit.
func clonePtrSlice(p *[]string) *[]string {
	if p == nil {
		return nil
	}
	s := slices.Clone(*p)
	return &s
}

// cloneMap returns a copy of m with each value replaced by f(value); nil stays nil.
func cloneMap[K comparable, V any](m map[K]V, f func(V) V) map[K]V {
	if m == nil {
		return nil
	}
	out := make(map[K]V, len(m))
	for k, v := range m {
		out[k] = f(v)
	}
	return out
}

// clonePtr returns a pointer to a copy of *p; nil stays nil.
func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Validate checks an overlay quietly, including unknown routing keys.
func Validate(overlay []byte) error {
	if _, err := parse(providerDefaults(), overlay, false); err != nil {
		return err
	}
	return checkRoutingKeys(overlay)
}

// ValidateOverlayChange also applies the existing sealed-auth change guard.
func ValidateOverlayChange(oldDoc, newDoc []byte) error {
	if len(oldDoc) == 0 {
		oldDoc = []byte("{}")
	}
	return checkOverlayDoc(oldDoc, newDoc, false)
}

// checkRoutingKeys refuses an overlay whose routing object carries a key Routing does not define (a typo).
func checkRoutingKeys(overlay []byte) error {
	top, err := decodeOverlayTop(string(overlay))
	if err != nil {
		return err
	}
	raw, ok := top["routing"]
	if !ok {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&Routing{}); err != nil {
		return fmt.Errorf("vault overlay/providers: routing: %w", err)
	}
	return nil
}

// regFile is a registry document: Registry's scalar fields plus the raw providers value (nested or flat).
type regFile struct {
	Registry
	Providers json.RawMessage `json:"providers"`
}

// decodeRegistry reads one registry document; a profile set to null maps to a nil *Provider (a removal).
func decodeRegistry(doc []byte, known map[string]string) (*Registry, error) {
	reg, _, err := decodeRegistryOrdered(doc, known)
	return reg, err
}

// decodeRegistryOrdered is decodeRegistry plus the profile names in document order, from the same decode.
func decodeRegistryOrdered(doc []byte, known map[string]string) (*Registry, []string, error) {
	var f regFile
	if err := json.Unmarshal(doc, &f); err != nil {
		return nil, nil, err
	}
	rows, order, err := decodeRowsOrdered(f.Providers, known)
	if err != nil {
		return nil, nil, err
	}
	reg := f.Registry
	reg.Providers = map[string]*Provider{}
	for n, r := range rows {
		if r.raw == nil {
			reg.Providers[n] = nil
			continue
		}
		p := &Provider{}
		if err := json.Unmarshal(r.raw, p); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", n, err)
		}
		p.Provider = r.provider
		reg.Providers[n] = p
	}
	return &reg, order, nil
}

// Parse merges base with an optional overlay; the Registry is never nil, even on an error, so callers can fall back.
func Parse(base, overlay []byte) (*Registry, error) {
	return parse(base, overlay, true)
}

func parse(base, overlay []byte, warn bool) (*Registry, error) {
	reg, baseOrder, err := decodeRegistryOrdered(base, nil)
	if err != nil {
		return &Registry{Providers: map[string]*Provider{}}, fmt.Errorf("providers defaults: %w", err)
	}
	overlayOrder, mergeErr := mergeOverlay(reg, overlay)
	order := declaredOrder(reg, baseOrder, overlayOrder)
	order = renameAll(order, nameGithubRows(reg, warn))
	for n, p := range reg.Providers {
		p.Name = n
	}
	reg.order = order
	// Load-only: derived preset fields are never written back to the overlay.
	expandPresets(reg)
	decorateModels(reg)
	if mergeErr != nil {
		return reg, mergeErr
	}
	return reg, reg.validate()
}

// mergeOverlay applies overlay onto reg; on an error reg keeps the base, still named, ordered and expanded by Parse.
func mergeOverlay(reg *Registry, overlay []byte) ([]string, error) {
	if len(overlay) == 0 {
		return nil, nil
	}
	known := map[string]string{}
	for n, p := range reg.Providers {
		known[n] = p.Provider
	}
	o, order, err := decodeRegistryOrdered(overlay, known)
	if err == nil {
		err = applyOverlay(reg, o)
	}
	if err != nil {
		return profileOrder(providersField(overlay)), fmt.Errorf("vault overlay/providers: %w", err)
	}
	return order, nil
}

// applyOverlay merges overlay fields o into base, cell by cell for routes and whole-value for scalars.
func applyOverlay(base, o *Registry) error {
	if err := applyProviderOverlay(base, o); err != nil {
		return err
	}
	setIf(&base.Default, o.Default, o.Default != "")
	setIf(&base.Fallback, o.Fallback, o.Fallback != nil)
	setIf(&base.OpencodePlugins, o.OpencodePlugins, o.OpencodePlugins != nil)
	setIf(&base.AgentPlans, o.AgentPlans, o.AgentPlans != nil)
	setIf(&base.AgentPlanFormat, o.AgentPlanFormat, o.AgentPlanFormat != "")
	applyRoutingOverlay(&base.Routing, &o.Routing)
	return nil
}

// applyProviderOverlay merges o's profiles into base; a null profile removes a built-in.
func applyProviderOverlay(base, o *Registry) error {
	if base.Providers == nil {
		base.Providers = map[string]*Provider{}
	}
	var errs []error
	for _, n := range slices.Sorted(maps.Keys(o.Providers)) {
		if p, prev := o.Providers[n], base.Providers[n]; p != nil && prev != nil && prev.Provider != p.Provider {
			errs = append(errs, fmt.Errorf("profile %q is defined under both %s and %s; profile names are unique across providers",
				n, prev.Provider, p.Provider))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	for n, p := range o.Providers {
		// "name": null removes a built-in
		if p == nil {
			delete(base.Providers, n)
			continue
		}
		base.Providers[n] = p
	}
	return nil
}

// applyRoutingOverlay merges o into base: cells cell by cell, every other field replaced whole when set.
func applyRoutingOverlay(base, o *Routing) {
	mergeCells(base, o)
	// an overlay replaces the weights whole, per its docstring
	setIf(&base.Weights, o.Weights, o.Weights != nil)
	setIf(&base.ServedAware, o.ServedAware, o.ServedAware != nil)
	setIf(&base.ClaudeAnywhere, o.ClaudeAnywhere, o.ClaudeAnywhere != nil)
	setIf(&base.Classifier, o.Classifier, o.Classifier != nil)
	setIf(&base.Pool, o.Pool, o.Pool != "")
	setIf(&base.ModelRoutes, o.ModelRoutes, o.ModelRoutes != nil)
	setIf(&base.SpendCap.SessionUSD, o.SpendCap.SessionUSD, o.SpendCap.SessionUSD != nil)
	setIf(&base.SpendCap.DayUSD, o.SpendCap.DayUSD, o.SpendCap.DayUSD != nil)
	for name, ladder := range o.Ladders {
		if base.Ladders == nil {
			base.Ladders = map[string][]Rung{}
		}
		// a ladder is one owned list: replaced whole by name
		base.Ladders[name] = ladder
	}
	applyOpencodeOverlay(&base.Opencode, &o.Opencode)
}

// mergeCells copies o's route cells into base cell by cell.
func mergeCells(base, o *Routing) {
	for agent, aliases := range o.Cells {
		if base.Cells == nil {
			base.Cells = map[string]map[string]RouteCell{}
		}
		if base.Cells[agent] == nil {
			base.Cells[agent] = map[string]RouteCell{}
		}
		maps.Copy(base.Cells[agent], aliases)
	}
}

// applyOpencodeOverlay replaces each opencode field whole when the overlay sets it.
func applyOpencodeOverlay(base, o *OpencodeRouting) {
	setIf(&base.Ladder, o.Ladder, o.Ladder != nil)
	setIf(&base.WorkRepoMarkers, o.WorkRepoMarkers, o.WorkRepoMarkers != nil)
	setIf(&base.FreeTiers, o.FreeTiers, o.FreeTiers != nil)
	setIf(&base.FreeFirstOutput, o.FreeFirstOutput, o.FreeFirstOutput != "")
}

// setIf stores v in *dst when set.
func setIf[T any](dst *T, v T, set bool) {
	if set {
		*dst = v
	}
}

// ProfileNames lists the provider names straight off disk (no network), for tab completion.
func ProfileNames() []string {
	reg, err := LoadShared()
	if err != nil {
		return nil
	}
	return reg.Names()
}

func nameGithubRows(reg *Registry, warn bool) map[string]string {
	logins, names := map[string]string{}, []string{}
	for n, p := range reg.Providers {
		if p == nil {
			continue
		}
		names = append(names, n)
		if p.Provider == "github" && p.Login != "" {
			logins[n] = p.Login
		}
	}
	renames := githubRenames(logins, names, warn)
	rows := map[string]*Provider{}
	for old, name := range renames {
		rows[name] = reg.Providers[old]
		delete(reg.Providers, old)
	}
	maps.Copy(reg.Providers, rows)
	yieldOpencodeID(reg)
	return renames
}

func yieldOpencodeID(reg *Registry) {
	held, github := map[string]bool{}, reg.ProfilesOf("github")
	for _, n := range github {
		if p := reg.Providers[n]; p.Login != "" && p.OpencodeID != "" {
			held[p.OpencodeID] = true
		}
	}
	for _, n := range github {
		if p := reg.Providers[n]; p.Login == "" && held[p.OpencodeID] {
			p.OpencodeID = ""
		}
	}
}

var warnedRenames sync.Map

// loginRenames is vault.LoginRenames with each collision warning printed once per process.
func loginRenames(logins map[string]string, names []string) map[string]string {
	return githubRenames(logins, names, true)
}

func githubRenames(logins map[string]string, names []string, warn bool) map[string]string {
	renames, warns := vault.LoginRenames(logins, names)
	if !warn {
		return renames
	}
	for _, w := range warns {
		if _, dup := warnedRenames.LoadOrStore(w, true); !dup {
			fmt.Fprintln(os.Stderr, "warning: "+w)
		}
	}
	return renames
}

func renameAll(names []string, renames map[string]string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = cmp.Or(renames[n], n)
	}
	return out
}
