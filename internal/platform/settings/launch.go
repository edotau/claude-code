package settings

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// LaunchSettings is the --settings layer of every Claude launch; ownerHosts are the tailnet-verified owner machines.
func LaunchSettings(databricks bool, plansDir string, ownerHosts []string) (map[string]any, error) {
	var auto map[string]any
	if err := json.Unmarshal(assets.SettingsAutoMode(), &auto); err != nil {
		return nil, fmt.Errorf("embedded automode.json: %w", err)
	}
	if len(ownerHosts) > 0 {
		env, _ := auto["environment"].([]any)
		auto["environment"] = append(env, "Owner hosts: Tailscale reports these machines as online on this machine's tailnet "+
			"and owned by the same Tailscale user, so they are the owner's own machines (names, addresses and ssh aliases): "+
			strings.Join(ownerHosts, "; ")+".")
	}
	doc := map[string]any{"autoMode": auto}
	maps.Copy(doc, missingTemplateKeys(Template(), userSettings()...))
	// A settings file with its own permissions block drops the template's; Claude Code unions these allows with it.
	if _, fromTemplate := doc["permissions"]; !fromTemplate {
		var tmpl struct {
			Permissions struct {
				Allow []any `json:"allow"`
			} `json:"permissions"`
		}
		if err := json.Unmarshal(Template(), &tmpl); err != nil {
			return nil, fmt.Errorf("embedded settings template: %w", err)
		}
		if len(tmpl.Permissions.Allow) > 0 {
			doc["permissions"] = map[string]any{"allow": tmpl.Permissions.Allow}
		}
	}
	if databricks {
		doc["remoteControlAtStartup"] = false // Remote Control needs the claude.ai login; Databricks has none
		doc["disableRemoteControl"] = true
	}
	doc["hooks"] = launchHooks()
	if plansDir != "" { // native plan mode drafts in the repo's plan folder; empty keeps Claude Code's default
		doc["plansDirectory"] = plansDir
	}
	return doc, nil
}

// launchGroups are the AgentOnly groups every Claude launch carries: Tavily web answers, the instruction-file gate.
var launchGroups = []string{"web", "safety-claude-edit"}

// launchHooks is each launch group's entries, by event.
func launchHooks() map[string]any {
	out := map[string]any{}
	for _, g := range Registry {
		if !slices.Contains(launchGroups, g.Name) {
			continue
		}
		for _, s := range g.Events {
			entry := map[string]any{"matcher": s.Matcher, "hooks": []any{map[string]any{
				"type": "command", "timeout": s.Seconds(), "command": s.Command()}}}
			prev, _ := out[s.Event].([]any)
			out[s.Event] = append(prev, entry)
		}
	}
	return out
}

// userSettings reads the user and cwd project settings files; a key any of them sets is never filled.
func userSettings() [][]byte {
	var out [][]byte
	for _, f := range []string{SettingsFile(), filepath.Join(".claude", "settings.json"),
		filepath.Join(".claude", "settings.local.json")} {
		if b, err := os.ReadFile(f); err == nil { // a missing file sets no key
			out = append(out, b)
		}
	}
	return out
}

// PluginDirsEnv is the variable Claude Code reads its plugin folders from.
const PluginDirsEnv = "CLAUDE_CODE_PLUGIN_DIRS"

// seededPluginDirs is the literal older templates seeded into settings.json; PluginDirs replaces it at launch.
const seededPluginDirs = "~/.claude/mods/slash-usage:~/.claude/mods/dispatch-spawn:~/.claude/mods/codemode"

// launchMods are the mods/ plugins every harness launch loads, in load order.
var launchMods = []string{"slash-usage", "dispatch-spawn", "codemode", "agents-band"}

// PluginDirs is launchMods under the config dir with home written as ~: ~/.claude/mods/... unless the dir is moved.
func PluginDirs() string {
	dirs := make([]string, len(launchMods))
	for i, m := range launchMods {
		dirs[i] = paths.ShortHome(filepath.Join(paths.ConfigDir(), "mods", m))
	}
	return strings.Join(dirs, string(filepath.ListSeparator))
}

// missingTemplateKeys returns the template's keys, plus PluginDirs, that no settings file sets; env fills key by key.
func missingTemplateKeys(tmpl []byte, files ...[]byte) map[string]any {
	var t map[string]any
	_ = json.Unmarshal(tmpl, &t) // the embedded template always parses; a bad one fills nothing
	if t == nil {
		return nil
	}
	env, _ := t["env"].(map[string]any)
	if env == nil {
		env = map[string]any{}
		t["env"] = env
	}
	env[PluginDirsEnv] = PluginDirs()
	for _, f := range files {
		var u map[string]any
		_ = json.Unmarshal(f, &u)
		userEnv, _ := u["env"].(map[string]any)
		for k, v := range userEnv {
			if k == PluginDirsEnv && v == seededPluginDirs { // a seeded copy of the old default is no user choice
				continue
			}
			delete(env, k)
		}
		for k := range u {
			delete(t, k)
		}
	}
	maps.DeleteFunc(env, func(k string, _ any) bool { return providers.IsSecretName(k) })
	delete(t, "$schema")
	delete(t, "env")
	if len(env) > 0 {
		t["env"] = env
	}
	return t
}
