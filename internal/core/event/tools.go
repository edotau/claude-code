package event

import (
	"encoding/json"
	"strings"
)

// IsBash reports whether the tool call runs a shell command in any supported agent dialect.
func (in HookInput) IsBash() bool {
	switch strings.ToLower(strings.TrimSpace(in.ToolName)) {
	case "bash", "run_command", "shell", "execute_command":
		return true
	default:
		return false
	}
}

// IsWrite reports whether the tool call creates or modifies a file in any supported agent dialect.
func (in HookInput) IsWrite() bool {
	switch strings.ToLower(strings.TrimSpace(in.ToolName)) {
	case "write", "edit", "multiedit", "write_file", "edit_file",
		"replace_file_content", "multi_replace_file_content", "write_to_file", "notebookedit":
		return true
	default:
		return false
	}
}

// IsRead reports whether the tool call reads a file in any supported agent dialect.
func (in HookInput) IsRead() bool {
	switch strings.ToLower(strings.TrimSpace(in.ToolName)) {
	case "read", "read_file", "view_file":
		return true
	default:
		return false
	}
}

// StopText is the final reply a Stop payload carries, under whichever key the agent's dialect uses; "" when none.
func (in HookInput) StopText() string {
	if in.LastAssistantMessage != "" {
		return in.LastAssistantMessage
	}
	var fields map[string]any
	if len(in.Raw) == 0 || json.Unmarshal(in.Raw, &fields) != nil {
		return ""
	}
	for _, key := range []string{"output", "response", "message", "content", "text"} {
		if s, ok := fields[key].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// ToolPaths returns all non-empty file path values present in ToolInput across supported dialects.
func (in HookInput) ToolPaths() []string {
	if len(in.ToolInput) == 0 {
		return nil
	}
	var out []string
	for _, key := range []string{
		"file_path", "filePath", "path", "Path", "target_file", "TargetFile", "AbsolutePath", "notebook_path",
	} {
		if value, ok := in.ToolInput[key].(string); ok && strings.TrimSpace(value) != "" {
			out = append(out, strings.TrimSpace(value))
		}
	}
	return out
}

// ToolPath returns the first non-empty file path carried by ToolInput across supported dialects.
func (in HookInput) ToolPath() string {
	for _, key := range []string{
		"file_path", "filePath", "path", "Path", "target_file", "TargetFile", "AbsolutePath", "notebook_path",
	} {
		if value, ok := in.ToolInput[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// ToolCommand returns the command string and its input key across supported agent dialects.
func (in HookInput) ToolCommand() (string, string) {
	if len(in.ToolInput) == 0 {
		return "", ""
	}
	for _, key := range []string{"command", "cmd", "CommandLine"} {
		if cmd, ok := in.ToolInput[key].(string); ok && strings.TrimSpace(cmd) != "" {
			return cmd, key
		}
	}
	return "", ""
}
