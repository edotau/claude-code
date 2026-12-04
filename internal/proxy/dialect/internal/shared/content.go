package shared

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

// PartLosses reports fields the target cannot represent. Signatures are wire-bound, not portable text.
func PartLosses(p msg.ContentPart, wire route.Wire, rep *loss.Report) {
	RawLosses(p.Raw, wire, "content", rep)
	if p.CacheControl != "" && wire != route.WireAnthropic {
		Note(rep, wire, "cache_control", loss.Dropped, "target has no per-part cache control")
	}
	if p.Signature != "" && (wire == route.WireOpenAI || wire == route.WireResponses || Foreign(p.Raw, wire)) {
		Note(rep, wire, "thinking.signature", loss.Dropped, "signature cannot be replayed on this wire")
	}
	if p.Kind == msg.PartRaw && Original(p.Raw, wire) == nil {
		Note(rep, wire, "content.raw", loss.Dropped, "opaque content belongs to another wire")
	}
}

// Foreign distinguishes explicitly tagged foreign content from caller-authored neutral content.
func Foreign(raw json.RawMessage, wire route.Wire) bool {
	return len(raw) > 0 && Original(raw, wire) == nil
}

// Signature only returns signatures that may be replayed on this wire.
func Signature(p msg.ContentPart, wire route.Wire) string {
	if Foreign(p.Raw, wire) {
		return ""
	}
	return p.Signature
}

// Base retains unknown part fields only when encoding back to their original wire.
func Base(p msg.ContentPart, wire route.Wire) map[string]any {
	out := make(map[string]any)
	if raw := Original(p.Raw, wire); raw != nil {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

// TextParts decodes the common string-or-array content union.
func TextParts(raw json.RawMessage, decode func(json.RawMessage) (msg.ContentPart, error)) ([]msg.ContentPart, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []msg.ContentPart{{Kind: msg.PartText, Text: text}}, nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, err
	}
	parts := make([]msg.ContentPart, 0, len(blocks))
	for _, b := range blocks {
		p, err := decode(b)
		if err != nil {
			return nil, err
		}
		parts = append(parts, p)
	}
	return parts, nil
}

// Text joins only text parts, reporting all other content rather than silently flattening it.
func Text(parts []msg.ContentPart, wire route.Wire, path string, rep *loss.Report) string {
	var b strings.Builder
	for _, p := range parts {
		PartLosses(p, wire, rep)
		if p.Kind == msg.PartText {
			b.WriteString(p.Text)
			continue
		}
		Note(rep, wire, path, loss.Dropped, "target field only accepts text")
	}
	return b.String()
}

// ToolError preserves a failed tool's semantic signal on wires without an is_error flag.
func ToolError(p msg.ContentPart, wire route.Wire, rep *loss.Report) string {
	if !p.IsError {
		return p.Text
	}
	Note(rep, wire, "tool_result.is_error", loss.Degraded, "error indicated by text prefix")
	return "[tool error] " + p.Text
}

// ImageURL converts inline bytes to a standard data URL.
func ImageURL(p msg.ContentPart) string {
	if p.URL != "" {
		return p.URL
	}
	return "data:" + p.MediaType + ";base64," + p.Data
}

// ReadImageURL separates base64 data URLs without fetching any remote image.
func ReadImageURL(p *msg.ContentPart, url string) {
	p.URL = url
	if !strings.HasPrefix(url, "data:") {
		return
	}
	header, data, ok := strings.Cut(strings.TrimPrefix(url, "data:"), ", ")
	if !ok {
		header, data, ok = strings.Cut(strings.TrimPrefix(url, "data:"), ",")
	}
	if ok && strings.HasSuffix(header, ";base64") {
		p.MediaType = strings.TrimSuffix(header, ";base64")
		p.Data = data
		p.URL = ""
	}
}

// Unknown reports unmodeled nested fields with no content in the report.
func Unknown(raw []byte, wire route.Wire, path string, rep *loss.Report, known ...string) {
	o, err := Parse(raw)
	if err != nil {
		return
	}
	for _, key := range known {
		delete(o, key)
	}
	for key := range o {
		Note(rep, wire, fmt.Sprintf("%s.%s", path, key), loss.Extra, "retained only in raw wire data")
	}
}

// StrictLoss reports the lack of strict schema enforcement on a target wire.
func StrictLoss(tools []msg.ToolDef, wire route.Wire, rep *loss.Report) {
	for i, t := range tools {
		if t.Strict {
			Note(rep, wire, fmt.Sprintf("tools[%d].strict", i), loss.Dropped, "strict schema enforcement unavailable")
		}
	}
}
