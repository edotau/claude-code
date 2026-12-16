package event

import "encoding/json"

// HookInput is a lenient hook JSON view; missing or wrong-typed fields read as zero and unknown keys survive in Raw.
type HookInput struct {
	Event          HookEvent      `json:"hook_event_name"`
	SessionID      string         `json:"session_id,omitempty"`
	CWD            string         `json:"cwd,omitempty"`
	TranscriptPath string         `json:"transcript_path,omitempty"`
	Prompt         string         `json:"prompt,omitempty"`
	ToolName       string         `json:"tool_name,omitempty"`
	ToolInput      map[string]any `json:"tool_input,omitempty"`
	ToolResponse   any            `json:"tool_response,omitempty"`
	Error          string         `json:"error,omitempty"`           // PostToolUseFailure: the tool's failure text
	PermissionMode string         `json:"permission_mode,omitempty"` // default, acceptEdits, plan, auto, ...
	AgentName      string         `json:"agent_name,omitempty"`
	AgentID        string         `json:"agent_id,omitempty"`
	// AgentTranscriptPath is the subagent's own transcript, which holds a report sent through a tool.
	AgentTranscriptPath  string `json:"agent_transcript_path,omitempty"`
	LastAssistantMessage string `json:"last_assistant_message,omitempty"`
	StopHookActive       bool   `json:"stop_hook_active,omitempty"`
	Trigger              string `json:"trigger,omitempty"` // PreCompact: manual or auto
	// Source is SessionStart's reason; an agent that sends none reads as a new session.
	Source StartSource `json:"source,omitempty"`
	// FilePath and LoadReason are InstructionsLoaded fields: the file the host loaded and session_start, compact, ...
	FilePath      string `json:"file_path,omitempty"`
	LoadReason    string `json:"load_reason,omitempty"`
	Model         string `json:"model,omitempty"`
	InvocationNum *int   `json:"invocation_num,omitempty"`
	Raw           []byte `json:"-"`
}

// StartSource is why a SessionStart fired: startup, resume, clear or compact.
type StartSource string

const (
	StartResume  StartSource = "resume"
	StartCompact StartSource = "compact"
)

// Continues reports a start that carries on an existing conversation, which has its own context and is not new.
func (s StartSource) Continues() bool {
	return s == StartResume || s == StartCompact
}

// UnmarshalJSON accepts agent key aliases; invalid JSON leaves in unchanged, while null decodes to an empty input.
func (in *HookInput) UnmarshalJSON(data []byte) error {
	var fields hookFields
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	next := HookInput{
		Event:                HookEvent(fields.text("hook_event_name", "hookEventName", "event")),
		SessionID:            fields.text("session_id", "sessionId", "conversationId"),
		CWD:                  fields.cwd(),
		TranscriptPath:       fields.text("transcript_path", "transcriptPath"),
		Prompt:               fields.text("prompt", "lastUserInput"),
		ToolName:             fields.text("tool_name", "toolName"),
		ToolInput:            fields.object("tool_input", "toolInput", "toolArgs"),
		ToolResponse:         fields.value("tool_response", "toolResponse", "toolResult", "tool_output", "toolOutput"),
		AgentID:              fields.text("agent_id", "agentId"),
		AgentTranscriptPath:  fields.text("agent_transcript_path", "agentTranscriptPath"),
		LastAssistantMessage: fields.text("last_assistant_message", "lastAssistantMessage"),
		StopHookActive:       fields.flag("stop_hook_active", "stopHookActive"),
		Trigger:              fields.text("trigger"),
		Source:               StartSource(fields.text("source")),
		FilePath:             fields.text("file_path"),
		LoadReason:           fields.text("load_reason"),
		Error:                fields.text("error"),
		PermissionMode:       fields.text("permission_mode", "permissionMode"),
		AgentName:            fields.text("agent_name", "agentName", "agent_type", "agentType"),
		Model:                fields.text("model", "modelName"),
		InvocationNum:        fields.intPtr("invocation_num", "invocationNum"),
		Raw:                  append([]byte(nil), data...),
	}
	call := hookFields(fields.object("toolCall"))
	if next.ToolName == "" {
		next.ToolName = call.text("name")
	}
	if next.ToolInput == nil {
		next.ToolInput = call.object("args")
	}
	*in = next
	return nil
}

// hookFields centralizes lenient access without introducing package-level helper functions.
type hookFields map[string]any

// text returns the first string-valued alias; wrong-typed values do not hide a usable alias.
func (f hookFields) text(keys ...string) string {
	for _, key := range keys {
		if value, ok := f[key].(string); ok {
			return value
		}
	}
	return ""
}

// flag returns the first boolean-valued alias, false when none is set.
func (f hookFields) flag(keys ...string) bool {
	for _, key := range keys {
		if value, ok := f[key].(bool); ok {
			return value
		}
	}
	return false
}

// intPtr returns the first integer-valued alias, or nil when absent or non-integral.
func (f hookFields) intPtr(keys ...string) *int {
	for _, key := range keys {
		switch value := f[key].(type) {
		case float64:
			n := int(value)
			if float64(n) == value {
				return &n
			}
		case int:
			n := value
			return &n
		}
	}
	return nil
}

// object also accepts toolArgs encoded as a JSON string; malformed strings read as absent.
func (f hookFields) object(keys ...string) map[string]any {
	for _, key := range keys {
		switch value := f[key].(type) {
		case map[string]any:
			return value
		case string:
			var object map[string]any
			if json.Unmarshal([]byte(value), &object) == nil && object != nil {
				return object
			}
		}
	}
	return nil
}

// value preserves any response shape, including strings, arrays, objects and booleans.
func (f hookFields) value(keys ...string) any {
	for _, key := range keys {
		if value, ok := f[key]; ok {
			return value
		}
	}
	return nil
}

// cwd reads the scalar directory keys first, then Gemini's first workspace path.
func (f hookFields) cwd() string {
	if cwd := f.text("cwd", "workingDirectory"); cwd != "" {
		return cwd
	}
	paths, _ := f["workspacePaths"].([]any)
	if len(paths) == 0 {
		return ""
	}
	path, _ := paths[0].(string)
	return path
}
