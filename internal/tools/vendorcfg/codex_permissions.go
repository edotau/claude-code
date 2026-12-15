package vendorcfg

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// CodexAppSettings holds the live approval, sandbox, and env policy from $CODEX_HOME/config.toml.
type CodexAppSettings struct {
	ApprovalPolicy  string
	SandboxMode     string
	ShellEnvInherit string
}

// IsBypass reports whether Codex is configured to run without confirmation prompts outside read-only mode.
func (s CodexAppSettings) IsBypass() bool {
	return strings.EqualFold(s.ApprovalPolicy, "never") && !strings.EqualFold(s.SandboxMode, "read-only")
}

// ReadCodexAppSettings decodes approval_policy, sandbox_mode, and shell_environment_policy from config.toml.
func ReadCodexAppSettings(configTOML []byte) (CodexAppSettings, bool) {
	if len(strings.TrimSpace(string(configTOML))) == 0 {
		return CodexAppSettings{}, false
	}
	var doc struct {
		ApprovalPolicy string `toml:"approval_policy"`
		SandboxMode    string `toml:"sandbox_mode"`
		ShellEnvPolicy struct {
			Inherit string `toml:"inherit"`
		} `toml:"shell_environment_policy"`
	}
	if err := toml.Unmarshal(configTOML, &doc); err != nil {
		return CodexAppSettings{}, false
	}
	out := CodexAppSettings{
		ApprovalPolicy:  strings.TrimSpace(doc.ApprovalPolicy),
		SandboxMode:     strings.TrimSpace(doc.SandboxMode),
		ShellEnvInherit: strings.TrimSpace(doc.ShellEnvPolicy.Inherit),
	}
	has := out.ApprovalPolicy != "" || out.SandboxMode != "" || out.ShellEnvInherit != ""
	return out, has
}

// MapClaudeToCodexFlags produces Codex -c/-a/-s launch flags preserving user config.toml and passthrough flags.
func MapClaudeToCodexFlags(
	claudeJSON []byte, app CodexAppSettings, scanGate string, passthrough []string,
) ([]string, error) {
	src, err := decodeClaudeSettings(claudeJSON)
	if err != nil {
		return nil, err
	}
	var flags []string
	if gate := strings.TrimSpace(scanGate); gate != "" {
		flags = append(flags, "-c", "shell_environment_policy.set.SCAN_GATE="+strconv.Quote(gate))
	}
	hasApproval := hasAnyFlag(passthrough,
		"-a", "--ask-for-approval", "--approve-for-me", "--dangerously-bypass-approvals-and-sandbox")
	hasSandbox := hasAnyFlag(passthrough, "-s", "--sandbox", "--dangerously-bypass-approvals-and-sandbox")
	mode := strings.ToLower(strings.TrimSpace(str(obj(src, "permissions"), "defaultMode")))
	if mode == "bypasspermissions" && app.ApprovalPolicy == "" && !hasApproval {
		flags = append(flags, "-a", "never")
		if app.SandboxMode == "" && !hasSandbox {
			flags = append(flags, "-s", "danger-full-access")
		}
	}
	if mode == "plan" && app.SandboxMode == "" && !hasSandbox {
		flags = append(flags, "-s", "read-only")
	}
	return flags, nil
}

// RenderCodexHarnessRules renders Starlark prefix_rule entries from Claude settings.json Bash deny/ask/allow rows.
func RenderCodexHarnessRules(claudeJSON []byte) ([]byte, error) {
	src, err := decodeClaudeSettings(claudeJSON)
	if err != nil {
		return nil, err
	}
	perms := obj(src, "permissions")
	var lines []string
	lines = append(lines, codexPrefixLines(stringList(perms["deny"]), "forbidden")...)
	lines = append(lines, codexPrefixLines(stringList(perms["ask"]), "prompt")...)
	lines = append(lines, codexPrefixLines(stringList(perms["allow"]), "allow")...)
	if len(lines) == 0 {
		return nil, nil
	}
	slices.Sort(lines)
	lines = slices.Compact(lines)
	return []byte(strings.Join(lines, "\n") + "\n"), nil
}

func codexPrefixLines(rows []string, decision string) []string {
	var out []string
	for _, row := range rows {
		tokens, ok := literalBashPrefixTokens(row)
		if !ok {
			continue
		}
		quoted := make([]string, len(tokens))
		for i, tok := range tokens {
			quoted[i] = strconv.Quote(tok)
		}
		out = append(out, fmt.Sprintf("prefix_rule(pattern = [%s], decision = %q)", strings.Join(quoted, ", "), decision))
	}
	return out
}

func literalBashPrefixTokens(row string) ([]string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(row), "Bash(")
	if !ok || !strings.HasSuffix(rest, ")") {
		return nil, false
	}
	arg := strings.TrimSpace(strings.TrimSuffix(rest, ")"))
	arg = strings.TrimSuffix(arg, ":*")
	arg = strings.TrimSuffix(arg, " *")
	arg = strings.TrimSpace(arg)
	if arg == "" || strings.ContainsAny(arg, "*?[\r\n|&;<>()$`'\"") {
		return nil, false
	}
	tokens := strings.Fields(arg)
	return tokens, len(tokens) > 0
}
