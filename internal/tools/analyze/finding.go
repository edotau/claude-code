// Package analyze provides report-only Markdown and plan diagnostics, without admission or safety gates.
package analyze

import "github.com/edotau/claude-code/internal/core/status"

// Finding uses one-based lines; zero denotes a file-wide or tool-availability note.
type Finding struct {
	File     string          `json:"file"`
	Line     int             `json:"line"`
	EndLine  int             `json:"end_line,omitempty"`
	Rule     string          `json:"rule"`
	Severity status.Severity `json:"severity"`
	Message  string          `json:"message"`
	Fixable  bool            `json:"fixable"`
}

func diagnostic(file string, line int, rule, message string) Finding {
	return Finding{File: file, Line: line, Rule: rule, Severity: status.SeverityLow, Message: message}
}
