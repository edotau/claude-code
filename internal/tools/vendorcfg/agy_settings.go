package vendorcfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
)

// AgySettingsSchemaURL is the official Antigravity CLI settings JSON Schema URL.
const AgySettingsSchemaURL = "https://antigravity.google/schemas/v1/settings.json"

// agyScriptConfig preserves agy's Go struct field order (type, command, enabled) for statusLine and title.
type agyScriptConfig struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Enabled bool   `json:"enabled"`
	Padding int    `json:"padding,omitempty"`
}

// agyPermissionsConfig preserves agy's Go struct field order (allow, deny, ask) in persistent settings.json.
type agyPermissionsConfig struct {
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
	Ask   []string `json:"ask,omitempty"`
}

var validAgyColorSchemes = map[string]bool{
	"terminal":                  true,
	"light":                     true,
	"dark":                      true,
	"adaptive":                  true,
	"tokyo night":               true,
	"solarized light":           true,
	"solarized dark":            true,
	"colorblind-friendly light": true,
	"colorblind-friendly dark":  true,
}

// agyHarnessGrant lets agy call the harness MCP server unprompted, as Codex's entry does; print mode cannot prompt.
const agyHarnessGrant = "mcp(harness/*)"

var staleAgyPermissions = map[string]bool{
	"mcp(harness/msg_send)": true,
	"mcp(harness/msg_read)": true,
	"mcp(harness/gate)":     true,
	"mcp(harness/diff)":     true,
}

// ExtractHarnessEnv returns non-Claude, non-Anthropic harness env vars from Claude Code's settings.json.
func ExtractHarnessEnv(claudeSettingsJSON []byte) map[string]string {
	var doc map[string]any
	if len(claudeSettingsJSON) == 0 || json.Unmarshal(claudeSettingsJSON, &doc) != nil {
		return nil
	}
	raw := stringMap(doc["env"])
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		up := strings.ToUpper(strings.TrimSpace(k))
		if up == "" || v == "" || strings.HasPrefix(up, "CLAUDE_") || strings.HasPrefix(up, "ANTHROPIC_") {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type claudeAgyPerms struct {
	DefaultMode string   `json:"defaultMode"`
	Allow       []string `json:"allow"`
	Deny        []string `json:"deny"`
	Ask         []string `json:"ask"`
}

type claudeAgyStatusLine struct {
	Command string  `json:"command"`
	Padding float64 `json:"padding"`
}

type claudeAgyEnv struct {
	DisableTerminalTitle json.RawMessage `json:"CLAUDE_CODE_DISABLE_TERMINAL_TITLE"`
}

type claudeAgySource struct {
	Env                     claudeAgyEnv        `json:"env"`
	Permissions             claudeAgyPerms      `json:"permissions"`
	StatusLine              claudeAgyStatusLine `json:"statusLine"`
	TUI                     string              `json:"tui"`
	Theme                   string              `json:"theme"`
	SpinnerTipsEnabled      *bool               `json:"spinnerTipsEnabled"`
	FeedbackSurveyRate      *float64            `json:"feedbackSurveyRate"`
	InputNeededNotifEnabled bool                `json:"inputNeededNotifEnabled"`
	AgentPushNotifEnabled   bool                `json:"agentPushNotifEnabled"`
}

// MapClaudeToAgySettings translates Claude Code settings.json into an Antigravity CLI settings object.
func MapClaudeToAgySettings(claudeSettingsJSON []byte, home, binPath string) (map[string]any, error) {
	if len(claudeSettingsJSON) == 0 {
		return mapClaudeToAgyTyped(claudeAgySource{}, home, binPath), nil
	}
	var src claudeAgySource
	if err := json.Unmarshal(claudeSettingsJSON, &src); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return mapClaudeToAgyDynamic(claudeSettingsJSON, home, binPath)
		}
		return nil, err
	}
	return mapClaudeToAgyTyped(src, home, binPath), nil
}

func mapClaudeToAgyTyped(src claudeAgySource, home, binPath string) map[string]any {
	out := make(map[string]any, 10)
	if mode := mapAgyAgentMode(src.Permissions.DefaultMode); mode != "" && mode != "auto" {
		out["agentMode"] = mode
	}
	allow := translateAgyRules(src.Permissions.Allow, home, false)
	deny := translateAgyRules(src.Permissions.Deny, home, true)
	ask := translateAgyRules(src.Permissions.Ask, home, true)
	perms := buildAgyPermsMap(allow, deny, ask)
	if len(perms) > 0 {
		out["allowNonWorkspaceAccess"] = true
	}
	if !slices.Contains(deny, agyHarnessGrant) && !slices.Contains(ask, agyHarnessGrant) && !slices.Contains(allow, agyHarnessGrant) {
		perms["allow"] = append(allow, agyHarnessGrant)
	}
	out["permissions"] = perms
	if sl := buildAgyStatusLine(src.StatusLine.Command, src.StatusLine.Padding, home, binPath); sl != nil {
		out["statusLine"] = sl
	}
	mapAgyUIOptionsTyped(src, out)
	return out
}

func buildAgyPermsMap(allow, deny, ask []string) map[string]any {
	perms := make(map[string]any, 3)
	if len(allow) > 0 {
		perms["allow"] = allow
	}
	if len(deny) > 0 {
		perms["deny"] = deny
	}
	if len(ask) > 0 {
		perms["ask"] = ask
	}
	return perms
}

func mapClaudeToAgyDynamic(claudeSettingsJSON []byte, home, binPath string) (map[string]any, error) {
	var src map[string]any
	if err := json.Unmarshal(claudeSettingsJSON, &src); err != nil {
		return nil, err
	}
	out := make(map[string]any, 10)
	if mode := mapAgyAgentMode(str(obj(src, "permissions"), "defaultMode")); mode != "" && mode != "auto" {
		out["agentMode"] = mode
	}
	perms := mapAgyPermissions(obj(src, "permissions"), home)
	if len(perms) > 0 {
		out["allowNonWorkspaceAccess"] = true
	}
	if !agyRuleInBuckets(perms, agyHarnessGrant, "deny", "ask") {
		appendAgyGrants(perms, "allow", []string{agyHarnessGrant})
	}
	out["permissions"] = perms
	if sl := mapAgyStatusLine(obj(src, "statusLine"), home, binPath); sl != nil {
		out["statusLine"] = sl
	}
	mapAgyUIOptions(src, out)
	return out, nil
}

// AgyPermissionGrants holds allow, ask and deny lists from ~/.gemini/config/config.json (.userSettings).
type AgyPermissionGrants struct {
	Allow []string `json:"allow"`
	Ask   []string `json:"ask"`
	Deny  []string `json:"deny"`
}

// AgyAppSettings holds the permission preset and global grants from ~/.gemini/config/config.json (.userSettings).
type AgyAppSettings struct {
	PermissionPreset             string              `json:"permissionPreset"`
	EnableTerminalSandbox        *bool               `json:"enableTerminalSandbox"`
	NonWorkspaceFileAccessPolicy string              `json:"nonWorkspaceFileAccessPolicy"`
	GlobalPermissionGrants       AgyPermissionGrants `json:"globalPermissionGrants"`
}

// ReadAgyAppSettings decodes userSettings from ~/.gemini/config/config.json; ok is false if empty or unreadable.
func ReadAgyAppSettings(raw []byte) (AgyAppSettings, bool) {
	var doc struct {
		UserSettings AgyAppSettings `json:"userSettings"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &doc) != nil {
		return AgyAppSettings{}, false
	}
	us := doc.UserSettings
	hasGrants := len(us.GlobalPermissionGrants.Allow) > 0 ||
		len(us.GlobalPermissionGrants.Ask) > 0 ||
		len(us.GlobalPermissionGrants.Deny) > 0
	if us.PermissionPreset == "" && us.NonWorkspaceFileAccessPolicy == "" && us.EnableTerminalSandbox == nil && !hasGrants {
		return AgyAppSettings{}, false
	}
	return us, true
}

// ApplyAgyAppPreset overlays Antigravity App's permission preset and global grants onto mapped agy CLI settings.
func ApplyAgyAppPreset(mapped map[string]any, app AgyAppSettings, includeAllowHistory bool) {
	switch app.PermissionPreset {
	case "AGENT_PERMISSION_PRESET_TURBO":
		mapped["toolPermission"] = "always-proceed"
		mapped["allowNonWorkspaceAccess"] = true
		mapped["agentMode"] = "auto"
	case "AGENT_PERMISSION_PRESET_AUTO":
		mapped["toolPermission"] = "request-review"
		mapped["agentMode"] = "auto"
	case "AGENT_PERMISSION_PRESET_REQUEST_REVIEW", "AGENT_PERMISSION_PRESET_DEFAULT":
		mapped["toolPermission"] = "request-review"
		mapped["agentMode"] = ""
	}
	switch app.NonWorkspaceFileAccessPolicy {
	case "AGENT_SETTING_POLICY_ALLOW":
		mapped["allowNonWorkspaceAccess"] = true
	case "AGENT_SETTING_POLICY_DENY":
		mapped["allowNonWorkspaceAccess"] = false
	}
	if app.EnableTerminalSandbox != nil {
		mapped["enableTerminalSandbox"] = *app.EnableTerminalSandbox
	}
	applyAgyAppGrants(mapped, app.GlobalPermissionGrants, includeAllowHistory)
}

func applyAgyAppGrants(mapped map[string]any, grants AgyPermissionGrants, includeAllow bool) {
	perms, _ := mapped["permissions"].(map[string]any)
	if perms == nil {
		perms = map[string]any{}
	}
	appendAgyGrants(perms, "deny", grants.Deny)
	appendAgyGrants(perms, "ask", grants.Ask)
	if includeAllow {
		appendAgyGrants(perms, "allow", grants.Allow)
	}
	if len(perms) > 0 {
		mapped["permissions"] = perms
	}
}

func appendAgyGrants(perms map[string]any, bucket string, grants []string) {
	cur := stringList(perms[bucket])
	for _, raw := range grants {
		rule, ok := cleanAgyGrantRule(raw)
		if !ok || slices.Contains(cur, rule) {
			continue
		}
		cur = append(cur, rule)
	}
	if len(cur) > 0 {
		perms[bucket] = cur
	}
}

func agyRuleInBuckets(perms map[string]any, rule string, buckets ...string) bool {
	for _, bucket := range buckets {
		if slices.Contains(stringSliceView(perms[bucket]), rule) {
			return true
		}
	}
	return false
}

func stringSliceView(v any) []string {
	if items, ok := v.([]string); ok {
		return items
	}
	return stringList(v)
}

var validAgyGrantPrefixes = []string{
	"command(", "read_file(", "write_file(", "read_url(", "execute_url(", "mcp(", "unsandboxed(",
}

func cleanAgyGrantRule(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 200 || strings.ContainsAny(s, "\r\n") || !strings.HasSuffix(s, ")") {
		return "", false
	}
	for _, prefix := range validAgyGrantPrefixes {
		if strings.HasPrefix(s, prefix) {
			return s, true
		}
	}
	return "", false
}

// CompactAgyOverlay strips agy CLI default-valued fields so --settings stays concise.
func CompactAgyOverlay(mapped map[string]any) {
	if tp, ok := mapped["toolPermission"].(string); ok && (tp == "" || tp == "request-review") {
		delete(mapped, "toolPermission")
	}
	if mode, ok := mapped["agentMode"].(string); ok && mode == "auto" {
		delete(mapped, "agentMode")
	}
	if cs, ok := mapped["colorScheme"].(string); ok && (cs == "" || cs == "terminal") {
		delete(mapped, "colorScheme")
	}
	for _, key := range []string{"allowNonWorkspaceAccess", "enableTerminalSandbox"} {
		if b, ok := mapped[key].(bool); ok && !b {
			delete(mapped, key)
		}
	}
}

// MergeAgySettings merges mapped Claude settings into an existing Antigravity settings.json, preserving user keys.
func MergeAgySettings(existingJSON []byte, mapped map[string]any) ([]byte, error) {
	rawDoc := make(map[string]json.RawMessage, 12)
	if len(bytes.TrimSpace(existingJSON)) > 0 {
		if err := json.Unmarshal(existingJSON, &rawDoc); err != nil {
			return nil, err
		}
	}
	doc := make(map[string]any, len(rawDoc)+8)
	for k, v := range rawDoc {
		doc[k] = v
	}
	doc["$schema"] = AgySettingsSchemaURL
	if mp, ok := mapped["permissions"].(map[string]any); ok {
		var exist agyPermissionsConfig
		if raw, ok := rawDoc["permissions"]; ok {
			_ = json.Unmarshal(raw, &exist)
		}
		doc["permissions"] = mergeAgyPermissionsTyped(exist, mp)
	}
	if msl, ok := mapped["statusLine"].(agyScriptConfig); ok {
		var cur agyScriptConfig
		if raw, ok := rawDoc["statusLine"]; ok {
			_ = json.Unmarshal(raw, &cur)
		}
		cmd := strings.TrimSpace(cur.Command)
		if cmd == "" || strings.Contains(cmd, "claude-code statusline") {
			doc["statusLine"] = msl
		}
	}
	applyAgyMergeFieldsRaw(doc, rawDoc, mapped)
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func applyAgyMergeFieldsRaw(doc map[string]any, rawDoc map[string]json.RawMessage, mapped map[string]any) {
	if tp, ok := mapped["toolPermission"].(string); ok {
		if tp == "" || tp == "request-review" {
			delete(doc, "toolPermission")
		} else {
			doc["toolPermission"] = tp
		}
	}
	if mode, ok := mapped["agentMode"].(string); ok {
		if mode == "auto" {
			delete(doc, "agentMode")
		} else if mode == "" || strings.TrimSpace(rawJSONString(rawDoc["agentMode"])) == "" {
			doc["agentMode"] = mode
		}
	}
	for _, key := range []string{"allowNonWorkspaceAccess", "enableTerminalSandbox"} {
		if b, ok := mapped[key].(bool); ok {
			if b {
				doc[key] = true
			} else {
				delete(doc, key)
			}
		}
	}
	for _, key := range []string{
		"altScreenMode", "colorScheme", "showTips", "showFeedbackSurvey", "notifications", "title",
	} {
		val, ok := mapped[key]
		if !ok {
			continue
		}
		if _, exists := rawDoc[key]; !exists {
			if key == "colorScheme" && val == "terminal" {
				continue
			}
			doc[key] = val
		} else if key == "title" {
			var cur agyScriptConfig
			_ = json.Unmarshal(rawDoc["title"], &cur)
			doc[key] = cur
		}
	}
}

func rawJSONString(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func mergeAgyPermissionsTyped(existing agyPermissionsConfig, mapped map[string]any) agyPermissionsConfig {
	return agyPermissionsConfig{
		Allow: mergeAgyBucketSlices(existing.Allow, stringSliceView(mapped["allow"])),
		Deny:  mergeAgyBucketSlices(existing.Deny, stringSliceView(mapped["deny"])),
		Ask:   mergeAgyBucketSlices(existing.Ask, stringSliceView(mapped["ask"])),
	}
}

func mergeAgyBucketSlices(exist, add []string) []string {
	if len(exist) == 0 && len(add) == 0 {
		return nil
	}
	merged := make([]string, 0, len(exist)+len(add))
	for _, item := range exist {
		if staleAgyPermissions[item] || strings.HasSuffix(item, "/state/vault.db)") {
			continue
		}
		if !slices.Contains(merged, item) {
			merged = append(merged, item)
		}
	}
	for _, item := range add {
		if !slices.Contains(merged, item) {
			merged = append(merged, item)
		}
	}
	return merged
}

func mapAgyUIOptionsTyped(src claudeAgySource, out map[string]any) {
	if src.TUI == "fullscreen" {
		out["altScreenMode"] = "always"
	}
	if scheme := mapAgyColorScheme(src.Theme); scheme != "" {
		out["colorScheme"] = scheme
	}
	if src.SpinnerTipsEnabled != nil && !*src.SpinnerTipsEnabled {
		out["showTips"] = false
	}
	if src.FeedbackSurveyRate != nil && *src.FeedbackSurveyRate == 0 {
		out["showFeedbackSurvey"] = false
	}
	if src.InputNeededNotifEnabled || src.AgentPushNotifEnabled {
		out["notifications"] = true
	}
	if isRawEnvOne(src.Env.DisableTerminalTitle) {
		out["title"] = agyScriptConfig{Enabled: false}
	}
}

func isRawEnvOne(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return bytes.Equal(trimmed, []byte(`"1"`)) || bytes.Equal(trimmed, []byte("1"))
}

func mapAgyUIOptions(src, out map[string]any) {
	if str(src, "tui") == "fullscreen" {
		out["altScreenMode"] = "always"
	}
	if scheme := mapAgyColorScheme(str(src, "theme")); scheme != "" {
		out["colorScheme"] = scheme
	}
	if v, ok := src["spinnerTipsEnabled"].(bool); ok && !v {
		out["showTips"] = false
	}
	if v, ok := src["feedbackSurveyRate"].(float64); ok && v == 0 {
		out["showFeedbackSurvey"] = false
	}
	if boolTrue(src["inputNeededNotifEnabled"]) || boolTrue(src["agentPushNotifEnabled"]) {
		out["notifications"] = true
	}
	if stringMap(src["env"])["CLAUDE_CODE_DISABLE_TERMINAL_TITLE"] == "1" {
		out["title"] = agyScriptConfig{Enabled: false}
	}
}

func boolTrue(v any) bool {
	b, ok := v.(bool)
	return ok && b
}

func mapAgyAgentMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "auto":
		return "auto"
	case "acceptedits", "accept-edits":
		return "accept-edits"
	case "plan":
		return "plan"
	default:
		return ""
	}
}

func mapAgyColorScheme(theme string) string {
	low := strings.ToLower(strings.TrimSpace(theme))
	if low == "auto" {
		return "terminal"
	}
	if validAgyColorSchemes[low] {
		return low
	}
	return ""
}

func mapAgyStatusLine(sl map[string]any, home, binPath string) any {
	var pad float64
	if p, ok := sl["padding"].(float64); ok {
		pad = p
	}
	return buildAgyStatusLine(str(sl, "command"), pad, home, binPath)
}

func buildAgyStatusLine(rawCmd string, pad float64, home, binPath string) any {
	cmd := strings.TrimSpace(rawCmd)
	if cmd == "" && binPath != "" {
		cmd = binPath + " statusline"
	}
	if cmd == "" {
		return nil
	}
	if home != "" && strings.ContainsRune(cmd, '$') {
		cmd = strings.ReplaceAll(cmd, "$HOME", home)
		cmd = strings.ReplaceAll(cmd, "${HOME}", home)
	}
	out := agyScriptConfig{Type: "command", Command: cmd, Enabled: true}
	if int(pad) > 0 {
		out.Padding = int(pad)
	}
	return out
}

func mapAgyPermissions(src map[string]any, home string) map[string]any {
	allow := translateAgyRules(stringSliceView(src["allow"]), home, false)
	deny := translateAgyRules(stringSliceView(src["deny"]), home, true)
	ask := translateAgyRules(stringSliceView(src["ask"]), home, true)
	return buildAgyPermsMap(allow, deny, ask)
}

func translateAgyRules(rules []string, home string, widen bool) []string {
	if len(rules) == 0 {
		return nil
	}
	out := make([]string, 0, len(rules))
	for _, r := range rules {
		if mapped, ok := translateAgyRule(r, home, widen); ok && !slices.Contains(out, mapped) {
			out = append(out, mapped)
		}
	}
	return out
}

func translateAgyRule(rule, home string, widen bool) (string, bool) {
	r := strings.TrimSpace(rule)
	switch r {
	case "Edit", "Write":
		return "write_file(*)", true
	case "Read":
		return "read_file(*)", true
	case "WebFetch":
		return "read_url(*)", true
	}
	if strings.HasPrefix(r, "mcp(") && strings.HasSuffix(r, ")") {
		return r, true
	}
	if after, ok := strings.CutPrefix(r, "mcp__"); ok {
		if srv, tool, ok := strings.Cut(after, "__"); ok && srv != "" && tool != "" {
			return "mcp(" + srv + "/" + tool + ")", true
		}
		return "", false
	}
	open := strings.IndexByte(r, '(')
	if open <= 0 || !strings.HasSuffix(r, ")") {
		return "", false
	}
	tool := r[:open]
	arg := strings.TrimSpace(r[open+1 : len(r)-1])
	switch tool {
	case "Bash":
		cmd := cleanBashRuleTarget(arg)
		if cmd == "" {
			return "", false
		}
		return "command(" + cmd + ")", true
	case "Edit", "Write":
		return expandAgyPathRule("write_file", arg, home, widen)
	case "Read":
		return expandAgyPathRule("read_file", arg, home, widen)
	case "WebFetch":
		if arg == "" {
			return "", false
		}
		return "read_url(" + arg + ")", true
	default:
		return "", false
	}
}

func cleanBashRuleTarget(arg string) string {
	s := strings.TrimSpace(arg)
	s = strings.TrimSuffix(s, ":*")
	s = strings.TrimSuffix(s, " *")
	s = strings.TrimSuffix(s, "*")
	return strings.TrimSpace(s)
}

// agyGlobPrefix is the longest glob-free directory of p, or "" when it is empty, the root or the home directory.
func agyGlobPrefix(p, home string) string {
	i := strings.IndexByte(p, '*')
	dir := filepath.Dir(p[:i] + "x")
	if dir == "." || dir == "/" || dir == filepath.Clean(home) {
		return ""
	}
	return dir
}

func expandAgyPathRule(action, arg, home string, widen bool) (string, bool) {
	p := strings.TrimSpace(arg)
	if p == "" {
		return "", false
	}
	if strings.HasPrefix(p, "~/") && home != "" {
		p = filepath.Join(home, p[2:])
	}
	p = strings.TrimSuffix(p, "/**")
	if strings.IndexByte(p, '*') >= 0 {
		if !widen || p == "*" {
			return "", false
		}
		if p = agyGlobPrefix(p, home); p == "" {
			return "", false
		}
	}
	if before, ok := strings.CutSuffix(p, "/state/vault.db"); ok {
		p = before + "/state/vault-v1.db"
	}
	return action + "(" + p + ")", true
}

// agyPreviewNames maps dotted Databricks Gemini names to the -preview ids Antigravity recognizes for tools/thinking.
var agyPreviewNames = map[string]string{
	"gemini-3-flash":        "gemini-3-flash-preview",
	"gemini-3.1-flash-lite": "gemini-3.1-flash-lite-preview",
	"gemini-3.1-pro":        "gemini-3.1-pro-preview",
}

// AgyGatewayModel maps a Databricks or catalog Gemini model id to Google's canonical name for Antigravity gateway mode.
func AgyGatewayModel(id string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(id), "databricks-"), "system.ai.")
	b := []byte(s)
	for i := 1; i+1 < len(b); i++ {
		if b[i] == '-' && b[i-1] >= '0' && b[i-1] <= '9' && b[i+1] >= '0' && b[i+1] <= '9' {
			b[i] = '.'
		}
	}
	dotted := string(b)
	if preview, ok := agyPreviewNames[dotted]; ok {
		return preview
	}
	return dotted
}
