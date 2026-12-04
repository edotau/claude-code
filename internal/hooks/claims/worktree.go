package claims

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

const peerLimit = 5

func (h *handler) claim(in event.HookInput) string {
	file := toolPath(in.ToolInput)
	if file == "" {
		return ""
	}
	if strings.TrimSpace(in.SessionID) == "" {
		return "File claim advisory: no session_id supplied; claim not recorded and edit is unaffected."
	}
	if h.ownerErr != nil {
		return fmt.Sprintf("File claim advisory: owner identity unavailable: %v; edit is unaffected.", h.ownerErr)
	}
	subject, err := h.subject(in.CWD, file)
	if err != nil {
		return fmt.Sprintf("File claim advisory: cannot resolve edited path: %v; edit is unaffected.", err)
	}
	claim := subagents.Claim{
		Kind: subagents.ClaimFile, Subject: subject,
		Holder: fmt.Sprintf("%d:%s", h.ownerPID, in.SessionID), AgentID: agentID(in.Raw), OwnerStart: h.ownerStart,
	}
	peers, err := h.store.Claim(claim)
	if err != nil {
		return fmt.Sprintf("File claim advisory: recording/check incomplete: %v; edit is unaffected.", err)
	}
	return overlapNote(subject, peers)
}

// Absolute canonical subjects isolate unrelated repositories and identify aliases of the same on-disk file.
func (h *handler) subject(cwd, file string) (string, error) {
	if !filepath.IsAbs(file) {
		if cwd == "" {
			cwd = h.root
		} else if !filepath.IsAbs(cwd) && h.root != "" {
			cwd = filepath.Join(h.root, cwd)
		}
		file = filepath.Join(cwd, file)
	}
	return fsx.Canonical(file)
}

func toolPath(input map[string]any) string {
	for _, key := range []string{"file_path", "filePath", "path", "Path"} {
		if value, ok := input[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func agentID(raw []byte) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	for _, key := range []string{"agent_id", "agentId"} {
		var value string
		if json.Unmarshal(fields[key], &value) == nil && value != "" {
			return value
		}
	}
	return ""
}

func overlapNote(subject string, claims []subagents.Claim) string {
	if len(claims) == 0 {
		return ""
	}
	peers := make([]string, 0, len(claims))
	for _, claim := range claims {
		peer := claim.Holder
		if claim.AgentID != "" {
			peer += " (agent " + claim.AgentID + ")"
		}
		peers = append(peers, peer)
	}
	slices.Sort(peers)
	peers = slices.Compact(peers)
	extra := ""
	if len(peers) > peerLimit {
		extra = fmt.Sprintf(" and %d more", len(peers)-peerLimit)
		peers = peers[:peerLimit]
	}
	return fmt.Sprintf("File claim advisory: %q overlaps live peer claim(s) held by %s%s. "+
		"Coordinate edits if useful; your claim is recorded and the edit may continue.",
		subject, strings.Join(peers, ", "), extra)
}
