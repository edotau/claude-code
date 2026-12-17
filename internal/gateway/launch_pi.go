package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/driver/pi"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/verb"
)

// piNative are the Pi subcommands and probes that manage the CLI and start no model session.
var piNative = []string{"install", "remove", "uninstall", "update", "list", "config", "auth", "mcp",
	"--version", "-v", "--help", "-h", "--export"}

// piKeyRef is the apiKey every harness provider in Pi's models.json carries; it marks the entries the launcher owns.
const piKeyRef = "$" + launch.DispatchTokenEnv

// newPiVerb is `claude-code pi`: Pi on the harness's proxy routes; `--launcher` is the bin/pi shim's entry.
func newPiVerb() verb.Verb {
	return verb.Verb{Name: PiBinName, Summary: "start the Pi runner with the harness's proxy routes in its models.json",
		Run: runPiLauncher}
}

// runPiLauncher passes management subcommands through and otherwise execs native Pi with the routes and a token.
func runPiLauncher(ctx context.Context, args []string, streams verb.IO) int {
	if len(args) > 0 && args[0] == "--launcher" {
		args = args[1:]
	}
	native, args := takeNative(PiBinName, args)
	if len(args) > 0 && slices.Contains(piNative, args[0]) {
		return execNative(PiBinName, native, args, streams)
	}
	if native == "" {
		var err error
		if native, err = lookVendor(PiBinName); err != nil {
			return verb.FailRuntime(streams, PiBinName, errors.New(`vendor CLI "pi" not found on PATH`))
		}
	}
	env, err := piLaunchEnv(ctx)
	if err != nil {
		return verb.FailRuntime(streams, PiBinName, err)
	}
	return verb.FailRuntime(streams, PiBinName, syscall.Exec(native, append([]string{native}, args...), env))
}

// piLaunchEnv writes the proxy routes into Pi's models.json and returns the env carrying this process's proxy token.
func piLaunchEnv(ctx context.Context) ([]string, error) {
	addr, err := ensureProxy(ctx)
	if err != nil {
		return nil, fmt.Errorf("proxy: %w", err)
	}
	store, err := OpenVaultReadOnly(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("open vault: %w", err)
	}
	defer func() { _ = store.Close() }()
	specs, err := piLaunchSpecs(ctx, addr, store)
	if err != nil {
		return nil, err
	}
	routes, err := pi.BuildPoolModelsJSON(launch.DispatchTokenEnv, specs)
	if err != nil {
		return nil, err
	}
	if err := mergePiModels(filepath.Join(paths.PiDir(), "models.json"), routes); err != nil {
		return nil, err
	}
	secret, err := auth.LoadRouterSecret(ctx, store)
	if err != nil {
		return nil, fmt.Errorf("router secret: %w", err)
	}
	signer, err := auth.NewSessionSigner(secret)
	if err != nil {
		return nil, err
	}
	tok := mintDaemonPoolToken(store, signer, route.AgentClaude)
	if tok == "" {
		return nil, errors.New("pi: no proxy token could be minted")
	}
	return piEnv(os.Environ(), loadHarnessEnv(ctx, ""), tok), nil
}

// piCell is one Pi provider of the launch: a profile on a surface, spoken in one wire.
type piCell struct {
	profile route.ProfileID
	surface route.Surface
	wire    route.Wire
}

// piLaunchSpecs groups verified Pi-runner entries per wire, pooling Databricks workspaces under one logical provider.
func piLaunchSpecs(ctx context.Context, addr string, store *vault.Store) ([]pi.PoolProviderSpec, error) {
	reg, err := LoadProviderRegistry(store)
	if err != nil {
		return nil, err
	}
	cat, err := LoadModelCatalog(store)
	if err != nil {
		return nil, err
	}
	provStateDir := filepath.Join(paths.StateDir(), "providers")
	inv, err := buildGatewayInventory(ctx, "", reg, cat, provStateDir, time.Now(),
		inventoryFilter{agent: route.AgentOpencode})
	if err != nil {
		return nil, err
	}
	serving := map[route.ModelID]bool{}
	for _, e := range inv.Entries {
		if e.Runner == route.RunnerPi && e.Verified && e.Provider == route.ProviderDatabricks &&
			e.Surface == route.SurfaceServing {
			serving[e.Model] = true
		}
	}
	prices := UsagePriceTable()
	cells, names := map[piCell][]string{}, map[piCell]map[string]string{}
	facts := map[string]pi.PoolModelFacts{}
	for _, e := range inv.Entries {
		if e.Runner != route.RunnerPi || !e.Verified ||
			(e.Provider == route.ProviderDatabricks && e.Surface == route.SurfaceGateway && serving[e.Model]) {
			continue
		}
		prof := e.Profile
		if e.Provider == route.ProviderDatabricks {
			prof = route.ProfileID(route.ProviderDatabricks)
		}
		c := piCell{profile: prof, surface: e.Surface, wire: e.Wire}
		if id := string(e.Model); !slices.Contains(cells[c], id) {
			cells[c] = append(cells[c], id)
			meta, ok := cat.Lookup(e.Model)
			facts[id] = piFactsFromMeta(prices, e.Model, meta, ok)
			if names[c] == nil {
				names[c] = map[string]string{}
			}
			names[c][id] = servedLabel(reg, e.Provider, e.Profile, e.Surface, e.Model)
		}
	}
	return piSpecsFromCells(addr, cells, names, facts)
}

func piSpecsFromCells(
	addr string, cells map[piCell][]string, names map[piCell]map[string]string, facts map[string]pi.PoolModelFacts,
) ([]pi.PoolProviderSpec, error) {
	out := make([]pi.PoolProviderSpec, 0, len(cells))
	for c, ids := range cells {
		base := launch.ProxyBaseForSurface(addr, c.profile, c.surface)
		slices.Sort(ids)
		out = append(out, pi.PoolProviderSpec{Wire: c.wire, Profile: c.profile, Surface: c.surface,
			BaseURL: piWireBaseURL(base, c.wire), Models: ids, Facts: facts, Names: names[c]})
	}
	if len(out) == 0 {
		return nil, errors.New("pi: the inventory holds no verified Pi route; run claude-code gateway models --discover")
	}
	return out, nil
}

// piEnv is the caller's env, then each harness entry it leaves unset, with the launch token replacing any earlier one.
func piEnv(caller, harness []string, tok string) []string {
	set := make(map[string]bool, len(caller))
	out := make([]string, 0, len(caller)+len(harness)+1)
	for _, kv := range caller {
		k, _, _ := strings.Cut(kv, "=")
		if k == launch.DispatchTokenEnv {
			continue
		}
		set[k] = true
		out = append(out, kv)
	}
	for _, kv := range harness {
		if k, _, _ := strings.Cut(kv, "="); !set[k] {
			out = append(out, kv)
		}
	}
	return append(out, launch.DispatchTokenEnv+"="+tok)
}

// mergePiModels replaces the harness's providers in Pi's models.json with routes and keeps every other entry.
func mergePiModels(path string, routes []byte) error {
	var add struct {
		Providers map[string]json.RawMessage `json:"providers"`
	}
	if err := json.Unmarshal(routes, &add); err != nil {
		return fmt.Errorf("pi routes: %w", err)
	}
	cur, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	doc, provs, err := readPiModels(path, cur)
	if err != nil {
		return err
	}
	for name, raw := range provs {
		if piHarnessOwned(raw) {
			delete(provs, name)
		}
	}
	for name, raw := range add.Providers {
		if _, foreign := provs[name]; !foreign {
			provs[name] = raw
		}
	}
	if doc["providers"], err = json.Marshal(provs); err != nil {
		return err
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if bytes.Equal(out, cur) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsx.WriteAtomic(path, out, 0o600)
}

// readPiModels decodes models.json into its top-level keys and its providers; an empty file is an empty document.
func readPiModels(path string, cur []byte) (map[string]json.RawMessage, map[string]json.RawMessage, error) {
	doc := map[string]json.RawMessage{}
	provs := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(cur)) == 0 {
		return doc, provs, nil
	}
	if err := json.Unmarshal(cur, &doc); err != nil {
		return nil, nil, fmt.Errorf("pi: %s: %w", path, err)
	}
	if raw, ok := doc["providers"]; ok {
		if err := json.Unmarshal(raw, &provs); err != nil {
			return nil, nil, fmt.Errorf("pi: %s providers: %w", path, err)
		}
	}
	if provs == nil {
		provs = map[string]json.RawMessage{}
	}
	return doc, provs, nil
}

func piHarnessOwned(raw json.RawMessage) bool {
	var p struct {
		APIKey string `json:"apiKey"`
	}
	return json.Unmarshal(raw, &p) == nil && p.APIKey == piKeyRef
}
