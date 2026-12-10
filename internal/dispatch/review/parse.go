package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

type wireFinding struct {
	Severity status.Severity `json:"severity"`
	File     string          `json:"file"`
	Line     int             `json:"line"`
	Claim    string          `json:"claim"`
}

type wireReview struct {
	Findings []wireFinding `json:"findings"`
	Verdict  string        `json:"verdict"`
}

var markdownFinding = regexp.MustCompile(`^\[?(CRITICAL|HIGH|MEDIUM|LOW)\]?:?\s+(\S+):([1-9][0-9]*)\s+(.+)$`)

// Parse requires explicit findings and a verdict; garbled, partial or ambiguous output is not a judgment.
func Parse(text string) ([]subagents.Finding, status.ReviewVerdict, error) {
	if len(text) > 4<<20 {
		return nil, "", errors.New("parse review: output exceeds 4 MiB")
	}
	report, err := parseReport(text)
	if err != nil {
		return nil, "", err
	}
	verdict, err := validateReport(report)
	if err != nil {
		return nil, "", err
	}
	findings := make([]subagents.Finding, 0, len(report.Findings))
	for i, item := range report.Findings {
		finding, err := convertFinding(item)
		if err != nil {
			return nil, "", fmt.Errorf("parse review finding %d: %w", i+1, err)
		}
		findings = append(findings, finding)
	}
	return findings, verdict, nil
}

func validateReport(report wireReview) (status.ReviewVerdict, error) {
	if report.Findings == nil {
		return "", errors.New("parse review: explicit findings array required, null is not a judgment")
	}
	switch report.Verdict {
	case "SHIP":
		if len(report.Findings) == 0 {
			return status.ReviewShip, nil
		}
	case "NEEDS_FIX":
		if len(report.Findings) > 0 {
			// The core vocabulary spells the needs-fix result FIX REQUIRED.
			return status.ReviewFixRequired, nil
		}
	}
	return "", fmt.Errorf("parse review: missing or inconsistent verdict %q", report.Verdict)
}

func convertFinding(item wireFinding) (subagents.Finding, error) {
	if !item.Severity.IsValid() || !validLocation(item.File, item.Line) || strings.TrimSpace(item.Claim) == "" {
		return subagents.Finding{}, errors.New("severity, repository-relative location and claim are required")
	}
	return subagents.Finding{Severity: item.Severity, File: item.File, Line: item.Line,
		Claim: strings.TrimSpace(item.Claim), Resolution: status.ResolutionOpen}, nil
}

// parseReport reads one judgment; a vendor CLI may repeat it (fenced, re-keyed, re-spaced), any other tail is refused.
func parseReport(text string) (wireReview, error) {
	var first wireReview
	rest := strings.TrimSpace(text)
	for n := 0; n == 0 || rest != ""; n++ {
		chunk, tail, err := nextChunk(rest)
		if err != nil {
			return first, err
		}
		if n > 0 && !strings.HasPrefix(chunk, "{") {
			return first, errors.New("parse review: trailing JSON content")
		}
		report, err := parseChunk(chunk)
		if err != nil {
			return first, fmt.Errorf("parse review: %w", err)
		}
		if n > 0 && !reflect.DeepEqual(first, report) {
			return first, errors.New("parse review: trailing JSON content")
		}
		first, rest = report, strings.TrimSpace(tail)
	}
	return first, nil
}

// nextChunk splits off one fenced block or one JSON value; any other text is Markdown and runs to the end.
func nextChunk(text string) (chunk, rest string, err error) {
	if strings.HasPrefix(text, "```") {
		return fenced(text)
	}
	if !strings.HasPrefix(text, "{") {
		return text, "", nil
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	var value json.RawMessage
	if decoder.Decode(&value) != nil {
		return text, "", nil // parseJSON reports the syntax error
	}
	end := decoder.InputOffset()
	return text[:end], text[end:], nil
}

func fenced(text string) (chunk, rest string, err error) {
	const closing = "\n```"
	header, body, ok := strings.Cut(text, "\n")
	end := strings.Index(body, closing)
	if !ok || end < 0 {
		return "", "", errors.New("parse review: incomplete code fence")
	}
	switch strings.TrimSpace(header) {
	case "```", "```json", "```markdown", "```md":
		return strings.TrimSpace(body[:end]), body[end+len(closing):], nil
	default:
		return "", "", errors.New("parse review: unsupported code fence")
	}
}

func parseChunk(chunk string) (wireReview, error) {
	if strings.HasPrefix(chunk, "{") {
		return parseJSON(chunk)
	}
	return parseMarkdown(chunk)
}

func parseJSON(text string) (wireReview, error) {
	var report wireReview
	if err := uniqueJSON(json.NewDecoder(strings.NewReader(text)), 0); err != nil {
		return report, err
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&report)
	return report, err
}

// Duplicate keys, including case variants accepted by encoding/json, cannot supply an unambiguous judgment.
func uniqueJSON(decoder *json.Decoder, depth int) error {
	if depth > 4 {
		return errors.New("review JSON nesting exceeds the response schema")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, compound := token.(json.Delim)
	if !compound {
		return nil
	}
	keys := make(map[string]bool)
	for decoder.More() {
		if delim == '{' {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			name = strings.ToLower(name)
			if !ok || keys[name] {
				return errors.New("invalid or duplicate JSON key")
			}
			keys[name] = true
		}
		if err := uniqueJSON(decoder, depth+1); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

func parseMarkdown(text string) (wireReview, error) {
	report := wireReview{Findings: []wireFinding{}}
	for n, raw := range strings.Split(text, "\n") {
		line := markdownLine(raw)
		if line == "" {
			continue
		}
		if report.Verdict != "" {
			return report, fmt.Errorf("content after verdict on line %d", n+1)
		}
		if value, ok := strings.CutPrefix(line, "VERDICT:"); ok {
			report.Verdict = strings.TrimSpace(value)
			if report.Verdict == "" {
				return report, errors.New("empty verdict")
			}
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(raw), "#") && (line == "Review" || line == "Findings") {
			continue
		}
		finding, err := parseFindingLine(line)
		if err != nil {
			return report, fmt.Errorf("line %d: %w", n+1, err)
		}
		report.Findings = append(report.Findings, finding)
	}
	return report, nil
}

func markdownLine(line string) string {
	line = strings.TrimSpace(line)
	line = strings.NewReplacer("**", "", "`", "").Replace(line)
	line = strings.TrimSpace(strings.TrimLeft(line, "#"))
	for _, prefix := range []string{"- ", "* ", "+ "} {
		line = strings.TrimPrefix(line, prefix)
	}
	return line
}

func parseFindingLine(line string) (wireFinding, error) {
	match := markdownFinding.FindStringSubmatch(line)
	if match == nil {
		return wireFinding{}, errors.New("expected SEVERITY file:line claim or VERDICT: SHIP|NEEDS_FIX")
	}
	n, err := strconv.Atoi(match[3])
	if err != nil {
		return wireFinding{}, fmt.Errorf("invalid line number: %w", err)
	}
	claim := strings.TrimSpace(match[4])
	for _, prefix := range []string{"- ", "– ", "— ", ": "} {
		claim = strings.TrimPrefix(claim, prefix)
	}
	return wireFinding{Severity: status.Severity(match[1]), File: match[2], Line: n, Claim: claim}, nil
}

func validLocation(file string, line int) bool {
	return line > 0 && filepath.IsLocal(file) && file != "." &&
		filepath.Clean(file) == file && !strings.ContainsAny(file, "\x00\r\n")
}

func validCitation(cite string) bool {
	i := strings.LastIndexByte(cite, ':')
	if i <= 0 {
		return false
	}
	line, err := strconv.Atoi(cite[i+1:])
	return err == nil && validLocation(cite[:i], line)
}
