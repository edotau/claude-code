package event

import (
	"encoding/json"
	"slices"
	"strings"
)

func (in HookInput) isToolIn(names ...string) bool {
	s := strings.TrimSpace(in.ToolName)
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] >= 0x80 {
			return slices.Contains(names, strings.ToLower(s))
		}
	}
	for _, n := range names {
		if len(s) == len(n) && in.equalASCIIFold(s, n) {
			return true
		}
	}
	return false
}

func (HookInput) equalASCIIFold(s, lower string) bool {
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

// IsBash reports whether the tool call runs a shell command in any supported agent dialect.
func (in HookInput) IsBash() bool {
	return in.isToolIn("bash", "run_command", "shell", "execute_command")
}

// IsWrite reports whether the tool call creates or modifies a file in any supported agent dialect.
func (in HookInput) IsWrite() bool {
	return in.isToolIn(
		"write", "edit", "multiedit", "write_file", "edit_file", "create", "apply_patch", "patch",
		"replace_file_content", "multi_replace_file_content", "write_to_file", "notebookedit",
	)
}

// IsRead reports whether the tool call reads a file in any supported agent dialect.
func (in HookInput) IsRead() bool {
	return in.isToolIn("read", "read_file", "view_file", "view")
}

// IsAgent reports whether the tool call spawns a subagent in any supported agent dialect.
func (in HookInput) IsAgent() bool {
	return in.isToolIn("agent", "task", "invoke_subagent", "subagent", "spawn_agent")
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
	for _, p := range in.applyPatchPaths() {
		if !slices.Contains(out, p) {
			out = append(out, p)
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
	if paths := in.applyPatchPaths(); len(paths) > 0 {
		return paths[0]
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

// ToolWrite reads a Write, Edit or MultiEdit call across Claude, Antigravity, OpenCode and Copilot dialects.
func (in HookInput) ToolWrite() (ToolWrite, bool) {
	for _, key := range []string{"content", "Content", "file_text"} {
		if content, ok := in.ToolInput[key].(string); ok {
			return ToolWrite{Whole: true, Content: content}, true
		}
	}
	if edit, ok := hookFields(in.ToolInput).edit(); ok {
		return ToolWrite{Edits: []ToolEdit{edit}}, true
	}
	var list []any
	for _, key := range []string{"edits", "Edits"} {
		if raw, ok := in.ToolInput[key].([]any); ok && len(raw) > 0 {
			list = raw
			break
		}
	}
	if len(list) == 0 {
		return in.applyPatchWrite()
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

// edit reads one replacement across Claude, Antigravity, OpenCode and Copilot key dialects.
func (f hookFields) edit() (ToolEdit, bool) {
	if oldText, hasOld := f["old_string"].(string); hasOld {
		if newText, hasNew := f["new_string"].(string); hasNew {
			all, _ := f["replace_all"].(bool)
			return ToolEdit{Old: oldText, New: newText, All: all}, true
		}
	}
	if oldText, hasOld := f["Target"].(string); hasOld {
		if newText, hasNew := f["Replacement"].(string); hasNew {
			return ToolEdit{Old: oldText, New: newText, All: true}, true
		}
	}
	if oldText, hasOld := f["oldString"].(string); hasOld {
		if newText, hasNew := f["newString"].(string); hasNew {
			all, _ := f["replaceAll"].(bool)
			return ToolEdit{Old: oldText, New: newText, All: all}, true
		}
	}
	if oldText, hasOld := f["old_str"].(string); hasOld {
		if newText, hasNew := f["new_str"].(string); hasNew {
			return ToolEdit{Old: oldText, New: newText}, true
		}
	}
	if oldText, hasOld := f["oldText"].(string); hasOld { // Pi's edits: [{oldText, newText}]
		if newText, hasNew := f["newText"].(string); hasNew {
			return ToolEdit{Old: oldText, New: newText}, true
		}
	}
	return ToolEdit{}, false
}

// applyPatchText extracts raw patch text of Codex apply_patch or OpenCode patch from command, input, patch, patchText.
func (in HookInput) applyPatchText() string {
	if !in.isToolIn("apply_patch", "patch") || len(in.ToolInput) == 0 {
		return ""
	}
	for _, key := range [...]string{"command", "input", "patch", "patchText"} {
		if s, ok := in.ToolInput[key].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// applyPatchPaths extracts unique file paths from Codex apply_patch headers.
func (in HookInput) applyPatchPaths() []string {
	text := in.applyPatchText()
	if text == "" {
		return nil
	}
	prefixes := [...]string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "}
	var out []string
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimRight(line, "\r")
		for _, pfx := range prefixes {
			if p, ok := strings.CutPrefix(trimmed, pfx); ok {
				if p = strings.TrimSpace(p); p != "" && !slices.Contains(out, p) {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// applyPatchWrite converts Codex apply_patch Add File and Update File hunks into ToolWrite.
func (in HookInput) applyPatchWrite() (ToolWrite, bool) {
	text := in.applyPatchText()
	if text == "" {
		return ToolWrite{}, false
	}
	if strings.Contains(text, "*** Add File: ") && !strings.Contains(text, "*** Update File: ") {
		return in.applyPatchAdd(text)
	}
	return in.applyPatchEdits(text)
}

func (HookInput) forEachPatchLine(text string, fn func(line string)) {
	for len(text) > 0 {
		idx := strings.IndexByte(text, '\n')
		if idx < 0 {
			fn(text)
			return
		}
		line := text[:idx]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		fn(line)
		text = text[idx+1:]
	}
}

func (in HookInput) applyPatchAdd(text string) (ToolWrite, bool) {
	var b strings.Builder
	inFile, added := false, false
	in.forEachPatchLine(text, func(line string) {
		switch {
		case strings.HasPrefix(line, "*** Add File: "):
			inFile = true
		case strings.HasPrefix(line, "*** "):
			inFile = false
		case inFile && strings.HasPrefix(line, "+"):
			if added {
				b.WriteByte('\n')
			}
			b.WriteString(line[1:])
			added = true
		}
	})
	if !added {
		return ToolWrite{}, false
	}
	return ToolWrite{Whole: true, Content: b.String()}, true
}

func (in HookInput) applyPatchEdits(text string) (ToolWrite, bool) {
	var edits []ToolEdit
	var oldBuf, newBuf strings.Builder
	hasOld, hasNew := false, false
	flush := func() {
		if hasOld || hasNew {
			edits = append(edits, ToolEdit{Old: oldBuf.String(), New: newBuf.String()})
			oldBuf.Reset()
			newBuf.Reset()
			hasOld, hasNew = false, false
		}
	}
	appendLine := func(b *strings.Builder, has *bool, s string) {
		if *has {
			b.WriteByte('\n')
		}
		b.WriteString(s)
		*has = true
	}
	inHunk := false
	in.forEachPatchLine(text, func(line string) {
		switch {
		case strings.HasPrefix(line, "@@"):
			flush()
			inHunk = true
		case strings.HasPrefix(line, "*** "):
			flush()
			inHunk = false
		case !inHunk || len(line) == 0:
		case line[0] == ' ':
			appendLine(&oldBuf, &hasOld, line[1:])
			appendLine(&newBuf, &hasNew, line[1:])
		case line[0] == '-':
			appendLine(&oldBuf, &hasOld, line[1:])
		case line[0] == '+':
			appendLine(&newBuf, &hasNew, line[1:])
		}
	})
	flush()
	return ToolWrite{Edits: edits}, len(edits) > 0
}

// codeModeTool is the bare tool name of a harness code-mode call in any agent's naming, or "" for another tool.
func (in HookInput) codeModeTool() string {
	servers := []string{"harness", "harness-mods"}
	name := strings.ToLower(strings.TrimSpace(in.ToolName))
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		srv, tool, _ := strings.Cut(rest, "__")
		if slices.Contains(servers, srv) {
			return tool
		}
		return ""
	}
	if srv, tool, ok := strings.Cut(name, "/"); ok {
		if slices.Contains(servers, srv) {
			return tool
		}
		return ""
	}
	for _, srv := range servers {
		if tool, ok := strings.CutPrefix(name, srv+"_"); ok {
			return tool
		}
	}
	return name
}

// isShellLanguage reports whether a code-mode language field names a shell; unset means bash.
func (HookInput) isShellLanguage(v any) bool {
	lang, _ := v.(string)
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "", "bash", "sh":
		return true
	}
	return false
}

// CodeModeShell returns the shell text a harness code-mode call (run_script, ctx_execute, ctx_batch,
// run_goroutines) would run; nil for any other tool and for scripts in a non-shell language.
func (in HookInput) CodeModeShell() []string {
	var out []string
	add := func(s string) {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	switch in.codeModeTool() {
	case "run_script":
		if in.isShellLanguage(in.ToolInput["language"]) {
			s, _ := in.ToolInput["script"].(string)
			add(s)
		}
	case "ctx_execute":
		if in.isShellLanguage(in.ToolInput["language"]) {
			s, _ := in.ToolInput["code"].(string)
			add(s)
		}
	case "ctx_batch":
		cmds, _ := in.ToolInput["commands"].([]any)
		for _, c := range cmds {
			s, _ := c.(string)
			add(s)
		}
	case "run_goroutines":
		tasks, _ := in.ToolInput["tasks"].([]any)
		for _, t := range tasks {
			task, _ := t.(map[string]any)
			if s, ok := task["script"].(string); ok && in.isShellLanguage(task["language"]) {
				add(s)
			}
		}
	}
	return out
}
