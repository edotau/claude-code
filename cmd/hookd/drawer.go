package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/edotau/claude-code/internal/platform/paths"
)

type subagentDrawerInput struct {
	SessionID string               `json:"session_id"`
	Tasks     []subagentDrawerTask `json:"tasks"`
}

type subagentDrawerTask struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"`
	Status      string   `json:"status"`
	Label       string   `json:"label"`
	Description string   `json:"description"`
	TokenCount  *float64 `json:"tokenCount"`
	StartTime   *float64 `json:"startTime"`
}

type subagentSavedReceipt struct {
	SessionID   string `json:"session_id"`
	AgentID     string `json:"agent_id"`
	AgentType   string `json:"agent_type"`
	Model       string `json:"model"`
	Description string `json:"description"`
}

type subagentModeReceipt struct {
	Mode string `json:"mode"`
}

type subagentDrawerRow struct {
	ID      string `json:"id"`
	Content string `json:"content"`
}

// printSubagentStatusLine renders NDJSON rows for Claude's native bottom subagent drawer from mod receipts.
func printSubagentStatusLine(stdin io.Reader, stdout, stderr io.Writer) {
	dir := subagentReceiptDir(paths.ConfigDir())
	if err := renderSubagentStatusLine(stdin, stdout, dir, time.Now()); err != nil {
		warn(stderr, "subagent-statusline: %v", err)
	}
}

func subagentReceiptDir(configDir string) string {
	pluginRoot := cmp.Or(strings.TrimSpace(os.Getenv("CLAUDE_PLUGIN_ROOT")), filepath.Join(configDir, "mods"))
	return filepath.Join(pluginRoot, ".runtime", "agent-names")
}

func subagentNativeEnabled(dir, sessionID string) bool {
	if sessionID != "" {
		raw, err := os.ReadFile(filepath.Join(dir, "mode-"+encodeAgentFileKey(sessionID)+".json"))
		if err == nil {
			var rec subagentModeReceipt
			if json.Unmarshal(raw, &rec) == nil {
				switch strings.ToLower(strings.TrimSpace(rec.Mode)) {
				case "native", "inline":
					return true
				case "legacy", "child", "off", "stock":
					return false
				}
			}
		}
	}
	envMode := strings.ToLower(strings.TrimSpace(os.Getenv("CLAUDE_CODE_AGENT_ROW_MODE")))
	return envMode != "legacy" && envMode != "child" && envMode != "off" && envMode != "stock"
}

func renderSubagentStatusLine(stdin io.Reader, stdout io.Writer, dir string, now time.Time) error {
	raw, err := io.ReadAll(stdin)
	if err != nil {
		return fmt.Errorf("read stdin: %w", err)
	}
	var payload subagentDrawerInput
	if json.Unmarshal(raw, &payload) != nil || strings.TrimSpace(payload.SessionID) == "" {
		return nil
	}
	if !subagentNativeEnabled(dir, payload.SessionID) {
		return nil
	}
	buf := bufio.NewWriter(stdout)
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	for _, task := range payload.Tasks {
		if task.Type != "local_agent" || task.ID == "" {
			continue
		}
		saved, ok := readSubagentReceipt(dir, payload.SessionID, task.ID)
		if !ok {
			continue
		}
		content := formatSubagentDrawerContent(task, saved, now)
		if content == "" {
			continue
		}
		if err := enc.Encode(subagentDrawerRow{ID: task.ID, Content: content}); err != nil {
			return fmt.Errorf("write row: %w", err)
		}
	}
	if err := buf.Flush(); err != nil {
		return fmt.Errorf("flush rows: %w", err)
	}
	return nil
}

func readSubagentReceipt(dir, sessionID, agentID string) (subagentSavedReceipt, bool) {
	path := filepath.Join(dir, "agent-"+encodeAgentFileKey(agentID)+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return subagentSavedReceipt{}, false
	}
	var saved subagentSavedReceipt
	if json.Unmarshal(raw, &saved) != nil {
		return subagentSavedReceipt{}, false
	}
	if saved.SessionID != sessionID || strings.TrimSpace(saved.Model) == "" {
		return subagentSavedReceipt{}, false
	}
	return saved, true
}

func formatSubagentDrawerContent(task subagentDrawerTask, saved subagentSavedReceipt, now time.Time) string {
	model := sanitizePrintable(strings.TrimSpace(saved.Model))
	if model == "" {
		return ""
	}
	activity := sanitizePrintable(cmp.Or(
		strings.TrimSpace(task.Label),
		strings.TrimSpace(task.Description),
		strings.TrimSpace(saved.Description),
	))
	activity = trimRedundantLead(activity, model, saved.AgentType)
	head := model
	if activity != "" {
		head = model + ": " + activity
	}
	if name := sanitizePrintable(saved.AgentType); name != "" && !strings.EqualFold(name, "pi") {
		head = fmt.Sprintf("%-9s %s", name, head)
	}
	parts := []string{head}
	if task.TokenCount != nil && *task.TokenCount >= 0 && *task.TokenCount < float64(math.MaxInt64) {
		parts = append(parts, formatIntCommas(int64(*task.TokenCount))+" tokens")
	}
	if task.Status == "running" && task.StartTime != nil && !math.IsNaN(*task.StartTime) && !math.IsInf(*task.StartTime, 0) {
		elapsed := max(int64(0), (now.UnixMilli()-int64(*task.StartTime))/1000)
		parts = append(parts, fmt.Sprintf("%ds", elapsed))
	}
	return strings.Join(parts, " · ")
}

func trimRedundantLead(activity, model, agentType string) string {
	if activity == "" {
		return ""
	}
	candidates := []string{model}
	for _, prefix := range []string{"databricks-", "system.ai."} {
		if strings.HasPrefix(strings.ToLower(model), prefix) {
			candidates = append(candidates, model[len(prefix):])
		}
	}
	if t := strings.TrimSpace(agentType); t != "" {
		candidates = append(candidates, t)
	}
	for _, lead := range candidates {
		if len(activity) >= len(lead) && strings.EqualFold(activity[:len(lead)], lead) {
			rest := activity[len(lead):]
			if rest == "" {
				return ""
			}
			if rest[0] == ':' {
				return strings.TrimSpace(rest[1:])
			}
		}
	}
	return activity
}

// encodeAgentFileKey matches JavaScript encodeURIComponent so Go and TypeScript produce identical file names.
func encodeAgentFileKey(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isURIComponentSafe(c) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0f])
	}
	return b.String()
}

func isURIComponentSafe(c byte) bool {
	if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '-', '_', '.', '!', '~', '*', '\'', '(', ')':
		return true
	}
	return false
}

func sanitizePrintable(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := false
	esc := 0 // 0=normal, 1=after ESC, 2=inside CSI sequence
	for _, r := range s {
		if esc == 1 {
			if r == '[' {
				esc = 2
			} else {
				esc = 0
			}
			continue
		}
		if esc == 2 {
			if r >= 0x40 && r <= 0x7e {
				esc = 0
			}
			continue
		}
		if r == 0x1b {
			esc = 1
			continue
		}
		if unicode.IsSpace(r) {
			if !inSpace && b.Len() > 0 {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		if unicode.IsPrint(r) {
			b.WriteRune(r)
			inSpace = false
		}
	}
	return strings.TrimSpace(b.String())
}

func formatIntCommas(n int64) string {
	raw := strconv.FormatInt(n, 10)
	if len(raw) <= 3 {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw) + len(raw)/3)
	rem := len(raw) % 3
	if rem > 0 {
		b.WriteString(raw[:rem])
	}
	for i := rem; i < len(raw); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(raw[i : i+3])
	}
	return b.String()
}
