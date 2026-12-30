package vendorcfg

import (
	"encoding/json"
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

// MapClaudeToAgySettings translates Claude Code settings.json into an Antigravity CLI settings object.
func MapClaudeToAgySettings(claudeSettingsJSON []byte, home, binPath string) (map[string]any, error) {
	var src map[string]any
	if len(claudeSettingsJSON) > 0 {
		if err := json.Unmarshal(claudeSettingsJSON, &src); err != nil {
			return nil, err
		}
	}
	out := map[string]any{}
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
		if slices.Contains(stringList(perms[bucket]), rule) {
			return true
		}
	}
	return false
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
	doc := map[string]any{}
	if len(strings.TrimSpace(string(existingJSON))) > 0 {
		if err := json.Unmarshal(existingJSON, &doc); err != nil {
			return nil, err
		}
	}
	doc["$schema"] = AgySettingsSchemaURL
	if mp, ok := mapped["permissions"].(map[string]any); ok {
		doc["permissions"] = mergeAgyPermissions(obj(doc, "permissions"), mp)
	}
	if msl, ok := mapped["statusLine"].(agyScriptConfig); ok {
		cur := obj(doc, "statusLine")
		cmd := strings.TrimSpace(str(cur, "command"))
		if cmd == "" || strings.Contains(cmd, "claude-code statusline") {
			doc["statusLine"] = msl
		}
	}
	applyAgyMergeFields(doc, mapped)
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func applyAgyMergeFields(doc, mapped map[string]any) {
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
		} else if mode == "" || strings.TrimSpace(str(doc, "agentMode")) == "" {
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
		if _, exists := doc[key]; !exists {
			if key == "colorScheme" && val == "terminal" {
				continue
			}
			doc[key] = val
		} else if key == "title" {
			doc[key] = agyScriptFromMap(obj(doc, "title"))
		}
	}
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

func agyScriptFromMap(m map[string]any) agyScriptConfig {
	cfg := agyScriptConfig{
		Type:    str(m, "type"),
		Command: str(m, "command"),
		Enabled: boolTrue(m["enabled"]),
	}
	if p, ok := m["padding"].(float64); ok && int(p) > 0 {
		cfg.Padding = int(p)
	}
	return cfg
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
	cmd := strings.TrimSpace(str(sl, "command"))
	if cmd == "" && binPath != "" {
		cmd = binPath + " statusline"
	}
	if cmd == "" {
		return nil
	}
	if home != "" {
		cmd = strings.ReplaceAll(cmd, "$HOME", home)
		cmd = strings.ReplaceAll(cmd, "${HOME}", home)
	}
	out := agyScriptConfig{Type: "command", Command: cmd, Enabled: true}
	if p, ok := sl["padding"].(float64); ok && int(p) > 0 {
		out.Padding = int(p)
	}
	return out
}

func mapAgyPermissions(src map[string]any, home string) map[string]any {
	allow := translateAgyRules(stringList(src["allow"]), home, false)
	deny := translateAgyRules(stringList(src["deny"]), home, true)
	ask := translateAgyRules(stringList(src["ask"]), home, true)
	out := map[string]any{}
	if len(allow) > 0 {
		out["allow"] = allow
	}
	if len(deny) > 0 {
		out["deny"] = deny
	}
	if len(ask) > 0 {
		out["ask"] = ask
	}
	return out
}

func translateAgyRules(rules []string, home string, widen bool) []string {
	var out []string
	for _, r := range rules {
		for _, mapped := range translateAgyRule(r, home, widen) {
			if mapped != "" && !slices.Contains(out, mapped) {
				out = append(out, mapped)
			}
		}
	}
	return out
}

func translateAgyRule(rule, home string, widen bool) []string {
	r := strings.TrimSpace(rule)
	switch r {
	case "Edit", "Write":
		return []string{"write_file(*)"}
	case "Read":
		return []string{"read_file(*)"}
	case "WebFetch":
		return []string{"read_url(*)"}
	}
	if strings.HasPrefix(r, "mcp(") && strings.HasSuffix(r, ")") {
		return []string{r}
	}
	if after, ok := strings.CutPrefix(r, "mcp__"); ok {
		parts := strings.SplitN(after, "__", 2)
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			return []string{"mcp(" + parts[0] + "/" + parts[1] + ")"}
		}
		return nil
	}
	open := strings.IndexByte(r, '(')
	if open <= 0 || !strings.HasSuffix(r, ")") {
		return nil
	}
	tool := r[:open]
	arg := strings.TrimSpace(r[open+1 : len(r)-1])
	switch tool {
	case "Bash":
		cmd := cleanBashRuleTarget(arg)
		if cmd == "" {
			return nil
		}
		return []string{"command(" + cmd + ")"}
	case "Edit", "Write":
		return expandAgyPathRules("write_file", arg, home, widen)
	case "Read":
		return expandAgyPathRules("read_file", arg, home, widen)
	case "WebFetch":
		if arg == "" {
			return nil
		}
		return []string{"read_url(" + arg + ")"}
	default:
		return nil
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

func expandAgyPathRules(action, arg, home string, widen bool) []string {
	p := strings.TrimSpace(arg)
	if p == "" {
		return nil
	}
	if strings.HasPrefix(p, "~/") && home != "" {
		p = filepath.Join(home, p[2:])
	}
	p = strings.TrimSuffix(p, "/**")
	if strings.Contains(p, "*") {
		if !widen || p == "*" {
			return nil
		}
		if p = agyGlobPrefix(p, home); p == "" {
			return nil
		}
	}
	if before, ok := strings.CutSuffix(p, "/state/vault.db"); ok {
		p = before + "/state/vault-v1.db"
	}
	return []string{action + "(" + p + ")"}
}

func mergeAgyPermissions(existing, mapped map[string]any) agyPermissionsConfig {
	mergeBucket := func(bucket string) []string {
		var merged []string
		for _, item := range stringList(existing[bucket]) {
			if staleAgyPermissions[item] || strings.HasSuffix(item, "/state/vault.db)") {
				continue
			}
			if !slices.Contains(merged, item) {
				merged = append(merged, item)
			}
		}
		for _, item := range stringList(mapped[bucket]) {
			if !slices.Contains(merged, item) {
				merged = append(merged, item)
			}
		}
		return merged
	}
	return agyPermissionsConfig{Allow: mergeBucket("allow"), Deny: mergeBucket("deny"), Ask: mergeBucket("ask")}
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
