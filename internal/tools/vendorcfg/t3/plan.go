// Package t3 plans and applies the harness's setup of the T3 Code host through T3's own server.
package t3

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// Action says what applying a plan does to one item.
type Action string

const (
	ActionAdd    Action = "add"
	ActionChange Action = "change"
	ActionKeep   Action = "keep"
	ActionSkip   Action = "skip"
)

// Kind is the part of T3's settings an item belongs to.
type Kind string

const (
	KindProvider   Kind = "provider"
	KindTools      Kind = "tools"
	KindTheme      Kind = "theme"
	KindAppearance Kind = "appearance"
)

// catalog is internal/assets/t3/defaults.json.
type catalog struct {
	Schema     int            `json:"schema"`
	Theme      string         `json:"theme"`
	Appearance map[string]any `json:"appearance"`
	Providers  []provider     `json:"providers"`
}

// provider is one T3 provider instance; Entry is the bin/host launcher it needs and PathKey the setting that names it.
type provider struct {
	ID       string         `json:"id"`
	Entry    string         `json:"entry"`
	PathKey  string         `json:"path_key"`
	Instance map[string]any `json:"instance"`
}

// Item is one planned change.
type Item struct {
	Kind   Kind   `json:"kind"`
	ID     string `json:"id"`
	Action Action `json:"action"`
	Detail string `json:"detail,omitempty"`
	value  map[string]any
}

// Plan is what T3 has against what the harness sets; Running reports whether T3's server answers for the folder.
type Plan struct {
	Schema  int    `json:"schema"`
	Dir     string `json:"dir"`
	Running bool   `json:"running"`
	Items   []Item `json:"items"`
	server  server
}

// Options names T3's data folder (default T3CODE_HOME, then ~/.t3), the launcher folder and the harness MCP server.
type Options struct {
	Dir     string
	HostDir string
	MCP     vendorcfg.MCPServer
}

// NewPlan reads T3's settings and lists what Apply would change; it writes nothing.
func NewPlan(o Options) (Plan, error) {
	var cat catalog
	if err := json.Unmarshal(assets.T3Defaults(), &cat); err != nil {
		return Plan{}, fmt.Errorf("t3 defaults: %w", err)
	}
	dir, err := dataDir(o.Dir)
	if err != nil {
		return Plan{}, err
	}
	p := Plan{Schema: 1, Dir: dir}
	p.server, p.Running = findServer(dir)
	settings, err := readDoc(filepath.Join(dir, "userdata", "settings.json"))
	if err != nil {
		return Plan{}, err
	}
	have, _ := settings["providerInstances"].(map[string]any)
	for _, row := range cat.Providers {
		p.Items = append(p.Items, planProvider(row, have, o.HostDir))
	}
	servers, _ := settings["mcpServers"].(map[string]any)
	p.Items = append(p.Items, planItem(KindTools, o.MCP.Name, servers[o.MCP.Name], mcpEntry(o.MCP)))
	theme := Item{Kind: KindTheme, ID: cat.Theme, Action: ActionChange}
	if settings["defaultTheme"] == cat.Theme {
		theme.Action = ActionKeep
	}
	client, err := readDoc(filepath.Join(dir, "userdata", clientSettings))
	if err != nil {
		return Plan{}, err
	}
	p.Items = append(p.Items, theme, planItem(KindAppearance, "fonts and layout", client, cat.Appearance))
	return p, nil
}

func dataDir(dir string) (string, error) {
	if dir == "" {
		dir = os.Getenv("T3CODE_HOME")
	}
	if dir != "" {
		return filepath.Abs(dir)
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".t3"), err
}

// readDoc reads a JSON object; a file T3 has not written yet is an empty one.
func readDoc(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	doc := map[string]any{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return doc, nil
}

func planProvider(row provider, have map[string]any, hostDir string) Item {
	want := row.Instance
	if row.Entry != "" {
		found, _ := filepath.Glob(filepath.Join(hostDir, filepath.FromSlash(row.Entry)))
		if len(found) == 0 {
			return Item{Kind: KindProvider, ID: row.ID, Action: ActionSkip, Detail: "no launcher " + filepath.Join(hostDir, row.Entry)}
		}
		if row.PathKey != "" {
			want = overlay(want, map[string]any{"config": map[string]any{row.PathKey: found[0]}})
		}
	}
	return planItem(KindProvider, row.ID, have[row.ID], want)
}

// planItem compares what T3 has with want laid over it, so a setting the harness does not name is kept.
func planItem(kind Kind, id string, have any, want map[string]any) Item {
	cur, _ := have.(map[string]any)
	item := Item{Kind: kind, ID: id, Action: ActionChange, value: overlay(cur, want)}
	switch {
	case len(cur) == 0:
		item.Action = ActionAdd
	case reflect.DeepEqual(normal(cur), normal(item.value)):
		item.Action = ActionKeep
	}
	return item
}

func overlay(base, over map[string]any) map[string]any {
	out := maps.Clone(base)
	if out == nil {
		out = map[string]any{}
	}
	for k, v := range over {
		sub, isMap := v.(map[string]any)
		cur, hasMap := out[k].(map[string]any)
		if isMap && hasMap {
			v = overlay(cur, sub)
		}
		out[k] = v
	}
	return out
}

// normal is v as decoded JSON, so values built in Go compare with values read from a file.
func normal(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if json.Unmarshal(raw, &out) != nil {
		return v
	}
	return out
}

func mcpEntry(s vendorcfg.MCPServer) map[string]any {
	env := []any{}
	for _, name := range slices.Sorted(maps.Keys(s.Env)) {
		env = append(env, map[string]any{"name": name, "value": s.Env[name], "sensitive": false})
	}
	return map[string]any{"enabled": true, "transport": map[string]any{
		"type": s.Transport, "command": s.Command, "args": s.Args, "env": env,
	}}
}
