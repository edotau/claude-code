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

// IsAgent reports whether the tool call spawns a subagent in any supported agent dialect.
func (in HookInput) IsAgent() bool {
	switch strings.ToLower(strings.TrimSpace(in.ToolName)) {
	case "agent", "task":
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

// TypedPrompt is the prompt without host-written blocks; "" means a background event, not something a person asked.
func (in HookInput) TypedPrompt() string {
	text := in.Prompt
	// The host wraps its own text in these tags when it submits a prompt no person typed.
	for _, tag := range []string{"system-reminder", "task-notification"} {
		open, end := "<"+tag, "</"+tag+">"
		for {
			i := strings.Index(text, open)
			if i < 0 {
				break
			}
			j := strings.Index(text[i:], end)
			if j < 0 {
				text = text[:i] // an unclosed block runs to the end of the prompt
				break
			}
			text = text[:i] + text[i+j+len(end):]
		}
	}
	return strings.TrimSpace(text)
}

// ToolEdit is one replacement a write call makes in a file's text.
type ToolEdit struct {
	Old string
	New string
	All bool
}

// ToolWrite is what a write call changes: the whole new text, or replacements applied in order.
type ToolWrite struct {
	Whole   bool
	Content string
	Edits   []ToolEdit
}

// ToolWrite reads a Write, Edit or MultiEdit call; ok is false for a write whose shape is not known here.
func (in HookInput) ToolWrite() (ToolWrite, bool) {
	if content, ok := in.ToolInput["content"].(string); ok {
		return ToolWrite{Whole: true, Content: content}, true
	}
	if edit, ok := hookFields(in.ToolInput).edit(); ok {
		return ToolWrite{Edits: []ToolEdit{edit}}, true
	}
	list, ok := in.ToolInput["edits"].([]any)
	if !ok || len(list) == 0 {
		return ToolWrite{}, false
	}
	var out ToolWrite
	for _, item := range list {
		fields, _ := item.(map[string]any)
		edit, ok := hookFields(fields).edit()
		if !ok {
			return ToolWrite{}, false
		}
		out.Edits = append(out.Edits, edit)
	}
	return out, true
}

// edit reads one old_string, new_string replacement.
func (f hookFields) edit() (ToolEdit, bool) {
	oldText, hasOld := f["old_string"].(string)
	newText, hasNew := f["new_string"].(string)
	if !hasOld || !hasNew {
		return ToolEdit{}, false
	}
	all, _ := f["replace_all"].(bool)
	return ToolEdit{Old: oldText, New: newText, All: all}, true
}
