package vscode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/paths/pathstest"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// hermeticVSCode isolates CLAUDE_CONFIG_DIR so backups never touch the real state dir.
func hermeticVSCode(t *testing.T) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
}

// writeFile writes content to path, failing the test on error.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

const jsoncOriginal = `{
  // local setting must survive
  "local.only": true,
  "terminal.integrated.copyOnSelection": false,
  "nested": {"local": 1,},
}`

// jsoncMergeFixture writes a template and a JSONC live settings file into one directory.
func jsoncMergeFixture(t *testing.T) (dir, tmpl, dest string) {
	t.Helper()
	hermeticVSCode(t)
	dir = t.TempDir()
	tmpl = filepath.Join(dir, "template.json")
	dest = filepath.Join(dir, "settings.json")
	writeFile(t, tmpl, `{
  "chatgpt.cliExecutable": "__CLAUDE_BIN__/codex",
  "terminal.integrated.copyOnSelection": true,
  "nested": {"template": true}
}`)
	writeFile(t, dest, jsoncOriginal)
	return dir, tmpl, dest
}

func TestSyncCheckLeavesJSONCUntouched(t *testing.T) {
	_, tmpl, dest := jsoncMergeFixture(t)
	result, err := syncSettings(tmpl, dest, "/opt/claude", "/opt/claude/bin", true)
	if err != nil || !result.Changed || result.Backup != "" {
		t.Fatalf("check = %+v err %v", result, err)
	}
	if body, _ := os.ReadFile(dest); string(body) != jsoncOriginal {
		t.Fatal("--check rewrote Machine settings")
	}
}

func TestSyncMergesJSONCAndBacksUp(t *testing.T) {
	dir, tmpl, dest := jsoncMergeFixture(t)
	result, err := syncSettings(tmpl, dest, "/opt/claude", "/opt/claude/bin", false)
	if err != nil || !result.Changed || result.Backup == "" {
		t.Fatalf("sync = %+v err %v", result, err)
	}
	body, _ := os.ReadFile(dest)
	for _, want := range []string{
		`"local.only": true`, `"template": true`, `"local": 1`,
		`/opt/claude/bin/codex`, `"terminal.integrated.copyOnSelection": true`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("merged settings missing %q:\n%s", want, body)
		}
	}
	if saved, _ := os.ReadFile(result.Backup); string(saved) != jsoncOriginal {
		t.Fatal("backup did not preserve the original JSONC")
	}
	if !strings.HasPrefix(result.Backup, filepath.Join(paths.StateDir(), "backups")) {
		t.Errorf("backup %q, want it under StateDir()/backups", result.Backup)
	}
	if siblings, _ := os.ReadDir(dir); len(siblings) != 2 {
		t.Errorf("files beside dest = %v, want only template.json and settings.json", siblings)
	}
}

func TestSettingsRetainsInlineAndFooterComments(t *testing.T) {
	_, tmpl, dest := jsoncMergeFixture(t)
	writeFile(t, dest, "// header\n{\n\"local.only\":true, // local\n\"nested\":{/* nested */\"local\":1},\n\"url\":\"https://example.com//literal\"\n}\n// footer\n")
	if _, err := syncSettings(tmpl, dest, "/opt/claude", "/opt/claude/bin", false); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	for _, comment := range []string{"// header", "// local", "/* nested */", "// footer"} {
		if strings.Count(string(body), comment) != 1 {
			t.Errorf("lost or duplicated %q: %s", comment, body)
		}
	}
	var merged map[string]any
	if err := json.Unmarshal(textutil.StripJSONC(body), &merged); err != nil || merged["url"] != "https://example.com//literal" {
		t.Fatalf("merged settings = %v, %v", merged, err)
	}
	if result, err := syncSettings(tmpl, dest, "/opt/claude", "/opt/claude/bin", false); err != nil || result.Changed {
		t.Fatalf("second merge = %+v, %v", result, err)
	}
}

func TestKeybindingsRetainsInlineAndFooterComments(t *testing.T) {
	tmpl, dest := keybindingsFixture(t, "// header\n[\n{\"key\":\"ctrl+k\",/* binding */\"command\":\"myExtension.doThing\"} // note\n]\n// footer\n")
	if _, err := syncKeybindings(tmpl, dest, false); err != nil {
		t.Fatal(err)
	}
	entries, body := readKeybindingEntries(t, dest)
	if len(entries) != 2 {
		t.Fatalf("entries = %v", entries)
	}
	for _, comment := range []string{"// header", "/* binding */", "// note", "// footer"} {
		if strings.Count(string(body), comment) != 1 {
			t.Errorf("lost or duplicated %q: %s", comment, body)
		}
	}
	if result, err := syncKeybindings(tmpl, dest, false); err != nil || result.Changed {
		t.Fatalf("second merge = %+v, %v", result, err)
	}
}

// A second sync against the now-merged file has nothing left to change.
func TestSyncJSONCIsIdempotent(t *testing.T) {
	_, tmpl, dest := jsoncMergeFixture(t)
	if _, err := syncSettings(tmpl, dest, "/opt/claude", "/opt/claude/bin", false); err != nil {
		t.Fatal(err)
	}
	result, err := syncSettings(tmpl, dest, "/opt/claude", "/opt/claude/bin", false)
	if err != nil || result.Changed {
		t.Fatalf("idempotent re-sync = %+v err %v", result, err)
	}
}

func vscodeRaceFixture(t *testing.T, live string) (tmpl, dest string) {
	t.Helper()
	dir := t.TempDir()
	tmpl = filepath.Join(dir, "template.json")
	dest = filepath.Join(dir, "settings.json")
	if err := os.WriteFile(tmpl, []byte(`{"terminal.integrated.copyOnSelection": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte(live), 0o600); err != nil {
		t.Fatal(err)
	}
	return tmpl, dest
}

// Guards the read-modify-write window: a foreign save between our read and write must abort the merge.
func TestSyncRefusesAStaleMerge(t *testing.T) {
	const original = `{"local.only": true}`
	const concurrent = `{"local.only": true, "saved.by.vscode": 42}`
	tmpl, dest := vscodeRaceFixture(t, original)

	beforeWrite = func(string) {
		if err := os.WriteFile(dest, []byte(concurrent), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { beforeWrite = nil })

	result, err := syncSettings(tmpl, dest, "/opt/claude", "/opt/claude/bin", false)
	if err == nil {
		t.Errorf("stale merge was accepted: %+v", result)
	}
	if result.Changed {
		t.Error("stale merge reported changed")
	}
	if body, _ := os.ReadFile(dest); string(body) != concurrent {
		t.Errorf("concurrent save was overwritten:\n got %s\nwant %s", body, concurrent)
	}
	if result.Backup != "" {
		t.Errorf("backup %s written for a merge that must not proceed", result.Backup)
	}
}

// A write serializes on a lock in harness state (never beside VS Code's file); --check creates nothing.
func TestSyncCheckCreatesNoLockFile(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	tmpl, dest := vscodeRaceFixture(t, `{"local.only": true}`)
	lock := filepath.Join(paths.StateDir(), "vscode.lock")
	if _, err := syncSettings(tmpl, dest, "/opt/claude", "/opt/claude/bin", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Errorf("--check created the lock (stat err %v)", err)
	}
	if _, err := syncSettings(tmpl, dest, "/opt/claude", "/opt/claude/bin", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Errorf("write path did not take the state lock: %v", err)
	}
	if _, err := os.Stat(dest + ".lock"); !os.IsNotExist(err) {
		t.Errorf("a lock was written beside VS Code's settings file")
	}
}

const userKeybindings = `// Place your key bindings in this file to override the defaults
[
  {"key": "ctrl+k ctrl+t", "command": "myExtension.doThing"}
]`

// readKeybindingEntries parses a (possibly JSONC) keybindings file.
func readKeybindingEntries(t *testing.T, path string) (entries []map[string]any, body []byte) {
	t.Helper()
	body, _ = os.ReadFile(path)
	if err := json.Unmarshal(textutil.StripJSONC(body), &entries); err != nil {
		t.Fatalf("merged keybindings did not parse: %v\n%s", err, body)
	}
	return entries, body
}

// User entries and a leading header comment survive a merge; template entries append in order.
func TestSyncKeybindingsAppendsTemplateEntriesPreservingUserEntryAndComment(t *testing.T) {
	tmpl, dest := keybindingsFixture(t, userKeybindings)
	dir := filepath.Dir(dest)
	result, err := syncKeybindings(tmpl, dest, false)
	if err != nil || !result.Changed || result.Backup == "" {
		t.Fatalf("syncKeybindings = %+v err %v", result, err)
	}
	entries, body := readKeybindingEntries(t, dest)
	if !strings.HasPrefix(string(body), "// Place your key bindings in this file to override the defaults") {
		t.Errorf("leading comment not preserved:\n%s", body)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2 (user + template):\n%s", len(entries), body)
	}
	if entries[0]["command"] != "myExtension.doThing" {
		t.Errorf("user entry was reordered: entries[0] = %v", entries[0])
	}
	if entries[1]["command"] != "workbench.action.terminal.newWithProfile" {
		t.Errorf("template entry not appended: entries[1] = %v", entries[1])
	}
	if !strings.HasPrefix(result.Backup, filepath.Join(paths.StateDir(), "backups")) {
		t.Errorf("backup %q, want it under StateDir()/backups", result.Backup)
	}
	if siblings, _ := os.ReadDir(dir); len(siblings) != 2 {
		t.Errorf("files beside dest = %v, want only keybindings.template.json and keybindings.json", siblings)
	}
}

// A '[' inside the header comment must not split it: the rewritten file has to stay parseable JSONC.
func TestSyncKeybindingsBracketInHeaderCommentStaysValid(t *testing.T) {
	user := "/* keep [these] bindings\n   as is */\n[\n  {\"key\": \"ctrl+k\", \"command\": \"myExtension.doThing\"}\n]\n"
	tmpl, dest := keybindingsFixture(t, user)
	if _, err := syncKeybindings(tmpl, dest, false); err != nil {
		t.Fatal(err)
	}
	entries, body := readKeybindingEntries(t, dest)
	if len(entries) != 2 || !strings.HasPrefix(string(body), "/* keep [these] bindings\n   as is */\n[") {
		t.Errorf("header comment mangled (%d entries):\n%s", len(entries), body)
	}
}

// TestSyncKeybindingsOverlappingCommentDelimiterStaysValid: in `/*/ keep */` the first "*/" overlaps the opener.
func TestSyncKeybindingsOverlappingCommentDelimiterStaysValid(t *testing.T) {
	user := "/*/ keep */\n[\n  {\"key\": \"ctrl+k\", \"command\": \"myExtension.doThing\"}\n]\n"
	tmpl, dest := keybindingsFixture(t, user)
	if _, err := syncKeybindings(tmpl, dest, false); err != nil {
		t.Fatal(err)
	}
	entries, body := readKeybindingEntries(t, dest)
	if len(entries) != 2 || !strings.HasPrefix(string(body), "/*/ keep */\n[") {
		t.Errorf("header comment mangled (%d entries):\n%s", len(entries), body)
	}
}

// A second run against the already-merged file has nothing left to change — no rewrite, no new backup.
func TestSyncKeybindingsIsIdempotent(t *testing.T) {
	tmpl, dest := keybindingsFixture(t, `[]`)
	if _, err := syncKeybindings(tmpl, dest, false); err != nil {
		t.Fatal(err)
	}
	result, err := syncKeybindings(tmpl, dest, false)
	if err != nil || result.Changed || result.Backup != "" {
		t.Fatalf("idempotent re-sync = %+v err %v", result, err)
	}
}

// A stale template entry — same command + profileName, different key — is replaced in place, not duplicated.
func TestSyncKeybindingsReplacesStaleEntryByCommandAndProfile(t *testing.T) {
	hermeticVSCode(t)
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "keybindings.template.json")
	dest := filepath.Join(dir, "keybindings.json")
	if err := os.WriteFile(tmpl, []byte(`[
  {"key": "ctrl+alt+1", "command": "workbench.action.terminal.newWithProfile", "args": {"profileName": "Claude"}}
]`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Stale: same command+profile, old key — a prior template version, before a key was renumbered.
	stale := `[
  {"key": "ctrl+shift+9", "command": "workbench.action.terminal.newWithProfile", "args": {"profileName": "Claude"}}
]`
	if err := os.WriteFile(dest, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := syncKeybindings(tmpl, dest, false)
	if err != nil || !result.Changed {
		t.Fatalf("syncKeybindings = %+v err %v", result, err)
	}
	var entries []map[string]any
	body, _ := os.ReadFile(dest)
	if err := json.Unmarshal(textutil.StripJSONC(body), &entries); err != nil {
		t.Fatalf("merged keybindings did not parse: %v\n%s", err, body)
	}
	if len(entries) != 1 {
		t.Fatalf("stale entry was duplicated instead of replaced: %d entries:\n%s", len(entries), body)
	}
	if entries[0]["key"] != "ctrl+alt+1" {
		t.Errorf("stale entry key not replaced: %v", entries[0])
	}
}

// --check reports the drift without writing dest or dropping a backup.
func TestSyncKeybindingsCheckReportsDriftWithoutWriting(t *testing.T) {
	tmpl, dest := keybindingsFixture(t, `[]`)
	original, _ := os.ReadFile(dest)

	result, err := syncKeybindings(tmpl, dest, true)
	if err != nil || !result.Changed {
		t.Fatalf("--check = %+v err %v, want Changed=true", result, err)
	}
	if result.Backup != "" {
		t.Errorf("--check produced a backup: %s", result.Backup)
	}
	if body, _ := os.ReadFile(dest); string(body) != string(original) {
		t.Error("--check rewrote keybindings.json")
	}
}

// Guards drift: every keybinding profileName must exist in the settings template's terminal profiles.
func TestKeybindingsTemplateProfilesExistInSettingsTemplate(t *testing.T) {
	var entries []map[string]any
	if err := json.Unmarshal(textutil.StripJSONC(assets.VSCodeKeybindingsTemplate()), &entries); err != nil {
		t.Fatalf("embedded keybindings template did not parse: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("embedded keybindings template has no entries")
	}

	var settings map[string]any
	if err := json.Unmarshal(textutil.StripJSONC(assets.VSCodeMachineSettingsTemplate()), &settings); err != nil {
		t.Fatalf("embedded settings template did not parse: %v", err)
	}
	profiles, ok := settings["terminal.integrated.profiles.linux"].(map[string]any)
	if !ok {
		t.Fatal("settings template missing terminal.integrated.profiles.linux")
	}

	for _, entry := range entries {
		args, _ := entry["args"].(map[string]any)
		profile, _ := args["profileName"].(string)
		if profile == "" {
			continue
		}
		if _, ok := profiles[profile]; !ok {
			t.Errorf("keybinding profileName %q has no matching terminal.integrated.profiles.linux entry", profile)
		}
	}
}

// defaultKeybindingsDest per platform: darwin/windows use the User dir; linux skips a headless vscode-server box.
func TestDefaultKeybindingsDestPerOS(t *testing.T) {
	cases := []struct {
		goos, name string
		dirs       []string
		want       []string // path under home; nil means skip
	}{
		{"darwin", "client", nil, []string{"Library", "Application Support", "Code", "User", "keybindings.json"}},
		{"windows", "client", nil, []string{"AppData", "Roaming", "Code", "User", "keybindings.json"}},
		{"linux", "server-only", []string{".vscode-server"}, nil},
		{"linux", "client-and-server", []string{".vscode-server", ".config/Code/User"}, []string{".config", "Code", "User", "keybindings.json"}},
		{"linux", "neither", nil, []string{".config", "Code", "User", "keybindings.json"}},
	}
	for _, tc := range cases {
		t.Run(tc.goos+"/"+tc.name, func(t *testing.T) {
			orig := keybindingsGOOS
			keybindingsGOOS = tc.goos
			t.Cleanup(func() { keybindingsGOOS = orig })
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			for _, d := range tc.dirs {
				if err := os.MkdirAll(filepath.Join(home, filepath.FromSlash(d)), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			dest, skip, note, err := defaultKeybindingsDest()
			if err != nil {
				t.Fatal(err)
			}
			want := "" // a skip returns no path and says why
			if tc.want != nil {
				want = filepath.Join(append([]string{home}, tc.want...)...)
			}
			if dest != want || skip != (tc.want == nil) || skip != (note != "") {
				t.Fatalf("= %q, skip %v, note %q; want %q", dest, skip, note, want)
			}
		})
	}
}

// A VS Code save landing after the backup but before the replace must be caught by the second staleness check.
func TestWriteGuardedRejectsSaveAfterBackup(t *testing.T) {
	hermeticVSCode(t)
	dest := filepath.Join(t.TempDir(), "settings.json")
	const original, saved = `{"local":1}`, `{"local":2}`
	writeFile(t, dest, original)
	reads := 0
	t.Cleanup(pathstest.SwapReadLive(func(name string) ([]byte, error) {
		if reads++; reads == 2 {
			if n := countBackups(t); n != 1 {
				t.Errorf("second check ran with %d backups on disk, want it after the one backup", n)
			}
			writeFile(t, dest, saved)
		}
		return os.ReadFile(name)
	}))

	result, err := writeGuarded(dest, "settings", []byte(original), []byte(`{"merged":true}`))
	if err == nil || !strings.Contains(err.Error(), "changed under the merge") || result.Changed {
		t.Fatalf("want stale-merge error after backup; got %+v, err %v", result, err)
	}
	if reads != 2 {
		t.Fatalf("WriteIfUnchanged read dest %d times, want 2", reads)
	}
	if body, _ := os.ReadFile(dest); string(body) != saved {
		t.Fatalf("concurrent save overwritten: got %s, want %s", body, saved)
	}
}

// countBackups counts the backup files under the hermetic cache dir.
func countBackups(t *testing.T) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(filepath.Join(paths.StateDir(), "backups"), func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func keybindingsFixture(t *testing.T, live string) (tmpl, dest string) {
	t.Helper()
	hermeticVSCode(t)
	dir := t.TempDir()
	tmpl = filepath.Join(dir, "keybindings.template.json")
	dest = filepath.Join(dir, "keybindings.json")
	if err := os.WriteFile(tmpl, []byte(`[
  {"key": "ctrl+alt+1", "command": "workbench.action.terminal.newWithProfile", "args": {"profileName": "Claude"}}
]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte(live), 0o600); err != nil {
		t.Fatal(err)
	}
	return tmpl, dest
}

func TestSyncDefaultTemplateRoutesTerminalProfiles(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir := t.TempDir()
	dest := filepath.Join(dir, "settings.json")
	claudeBin := filepath.Join(dir, "bin")
	result, err := syncSettings("", dest, dir, claudeBin, false)
	if err != nil || !result.Changed {
		t.Fatalf("Sync = %+v, err %v", result, err)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(body, &settings); err != nil {
		t.Fatal(err)
	}
	if got, want := settings["claudeCode.claudeProcessWrapper"], claudeBin+"/claude"; got != want {
		t.Errorf("claudeProcessWrapper = %v, want %q", got, want)
	}
	if got, want := settings["chatgpt.cliExecutable"], claudeBin+"/codex"; got != want {
		t.Errorf("chatgpt.cliExecutable = %v, want %q", got, want)
	}
	for _, platform := range []string{"linux", "osx"} {
		t.Run(platform, func(t *testing.T) {
			checkTerminalProfiles(t, settings, "terminal.integrated.profiles."+platform, claudeBin)
		})
	}
}

// checkTerminalProfiles asserts every vendor profile under key launches its claude-code verb via bash.
func checkTerminalProfiles(t *testing.T, settings map[string]any, key, claudeBin string) {
	t.Helper()
	profiles, ok := settings[key].(map[string]any)
	if !ok {
		t.Fatalf("missing profiles in %s", key)
	}
	for _, vendor := range []struct {
		profile string
		verb    string
	}{
		{"Claude", "claude"},
		{"Codex", "codex"},
		{"OpenCode", "opencode"},
		{"Gemini", "gemini"},
		{"Copilot", "copilot"},
	} {
		profile, ok := profiles[vendor.profile].(map[string]any)
		if !ok {
			t.Errorf("missing %s profile", vendor.profile)
			continue
		}
		if profile["path"] != "bash" {
			t.Errorf("%s path = %v, want bash", vendor.profile, profile["path"])
		}
		want := []any{"-lic", "exec " + claudeBin + "/claude-code " + vendor.verb}
		if !reflect.DeepEqual(profile["args"], want) {
			t.Errorf("%s args = %v, want %v", vendor.profile, profile["args"], want)
		}
	}
}

func TestSyncEscapesTemplatePaths(t *testing.T) {
	hermeticVSCode(t)
	dir := t.TempDir()
	tmpl, dest := filepath.Join(dir, "template.json"), filepath.Join(dir, "settings.json")
	writeFile(t, tmpl, `{"home":"__CLAUDE_HOME__", "bin":"__CLAUDE_BIN__/codex", "sh":"exec __CLAUDE_BIN__/claude-code claude"}`)
	home, bin := `/tmp/home"with\slash`, `/tmp/a"b c/bin`
	if _, err := syncSettings(tmpl, dest, home, bin, false); err != nil {
		t.Fatalf("sync with quoted paths: %v", err)
	}
	got := readStringSettings(t, dest)
	if got["home"] != home || got["bin"] != bin+"/codex" {
		t.Fatalf("rendered paths = %v, want home %q and bin %q", got, home, bin+"/codex")
	}
	if want := `exec '` + bin + `'/claude-code claude`; got["sh"] != want {
		t.Fatalf("shell profile = %q, want %q", got["sh"], want)
	}
	t.Setenv("HOME", dir)
	if _, err := syncSettings(tmpl, dest, home, filepath.Join(dir, ".claude", "bin"), false); err != nil {
		t.Fatal(err)
	}
	got = readStringSettings(t, dest)
	if want := `exec "$HOME"/.claude/bin/claude-code claude`; got["sh"] != want {
		t.Fatalf("home profile = %q, want %q", got["sh"], want)
	}
}

func readStringSettings(t *testing.T, path string) map[string]string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("merged JSON: %v", err)
	}
	return got
}

func TestSyncPinsGoOnlyWhenPresent(t *testing.T) {
	for _, present := range []bool{true, false} {
		hermeticVSCode(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		if present {
			bin := filepath.Join(home, ".local", "go", "bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(bin, "go"), "")
		}
		dest := filepath.Join(t.TempDir(), "settings.json")
		if _, err := syncSettings("", dest, home, "/opt/bin", false); err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		body, _ := os.ReadFile(dest)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if _, pinned := got[goPinKey]; pinned != present || got["go.toolsEnvVars"] == nil {
			t.Errorf("go present=%v: %s=%v, go.toolsEnvVars=%v", present, goPinKey, got[goPinKey], got["go.toolsEnvVars"])
		}
	}
}

func TestMain(m *testing.M) { os.Exit(hosttest.Main(m)) }

func TestSyncKeepsCustomProcessWrapper(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir := t.TempDir()
	dest := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(dest, []byte(`{"`+wrapperKey+`": "/opt/mine/claude"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := syncSettings("", dest, dir, filepath.Join(dir, "bin"), false); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(body, &settings); err != nil {
		t.Fatal(err)
	}
	if got := settings[wrapperKey]; got != "/opt/mine/claude" {
		t.Errorf("custom claudeProcessWrapper = %v, want kept", got)
	}
}

// The template's per-OS key lands in "key" (the only field keybindings.json reads); no per-OS field is written.
func TestForPlatformResolvesKey(t *testing.T) {
	in := []map[string]any{{"key": "ctrl+alt+1", "mac": "cmd+alt+1", "command": "c"}, {"key": "shift+enter", "command": "s"}}
	for goos, want := range map[string]string{"darwin": "cmd+alt+1", "linux": "ctrl+alt+1", "windows": "ctrl+alt+1"} {
		out := forPlatform(in, goos)
		if out[0]["key"] != want || out[1]["key"] != "shift+enter" || out[0]["mac"] != nil {
			t.Errorf("%s: forPlatform = %v, want key %s and no mac field", goos, out, want)
		}
	}
	if in[0]["key"] != "ctrl+alt+1" || in[0]["mac"] == nil {
		t.Errorf("forPlatform changed its input: %v", in[0])
	}
}

func TestChatKeybindingJSON(t *testing.T) {
	for goos, wantKey := range map[string]string{
		"darwin":  "cmd+shift+m",
		"linux":   "ctrl+shift+m",
		"windows": "ctrl+shift+m",
	} {
		raw, err := ChatKeybindingJSON(goos)
		if err != nil {
			t.Fatalf("%s: ChatKeybindingJSON: %v", goos, err)
		}
		var entry map[string]any
		if err := json.Unmarshal(raw, &entry); err != nil {
			t.Fatalf("%s: unmarshal: %v", goos, err)
		}
		if entry["key"] != wantKey || entry["mac"] != nil ||
			entry["command"] != "workbench.action.terminal.sendSequence" {
			t.Errorf("%s: entry = %v, want key %q", goos, entry, wantKey)
		}
		args, _ := entry["args"].(map[string]any)
		if args["text"] != "claude-code agents msg --tui\r" {
			t.Errorf("%s: args = %v", goos, args)
		}
	}
}
