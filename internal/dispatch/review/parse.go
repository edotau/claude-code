package review

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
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
	Fixed    bool            `json:"fixed"`
	Fix      string          `json:"fix"`
}

type wireReview struct {
	Findings []wireFinding `json:"findings"`
	Verdict  string        `json:"verdict"`
}

var mdFormatReplacer = strings.NewReplacer("**", "", "`", "")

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
	findings := make([]subagents.Finding, len(report.Findings))
	for i, item := range report.Findings {
		finding, err := convertFinding(item)
		if err != nil {
			return nil, "", fmt.Errorf("parse review finding %d: %w", i+1, err)
		}
		findings[i] = finding
	}
	return findings, verdict, nil
}

// validateReport takes the verdict from what is left unfixed: SHIP may list fixes but no open finding.
func validateReport(report wireReview) (status.ReviewVerdict, error) {
	if report.Findings == nil {
		return "", errors.New("parse review: explicit findings array required, null is not a judgment")
	}
	open := slices.ContainsFunc(report.Findings, func(f wireFinding) bool { return !f.Fixed })
	switch {
	case report.Verdict == "SHIP" && !open, report.Verdict == "NEEDS_FIX" && !open && len(report.Findings) > 0:
		return status.ReviewShip, nil
	case report.Verdict == "NEEDS_FIX" && open:
		return status.ReviewFixRequired, nil
	}
	return "", fmt.Errorf("parse review: missing or inconsistent verdict %q", report.Verdict)
}

func convertFinding(item wireFinding) (subagents.Finding, error) {
	if !item.Severity.IsValid() || !validLocation(item.File, item.Line) || strings.TrimSpace(item.Claim) == "" {
		return subagents.Finding{}, errors.New("severity, repository-relative location and claim are required")
	}
	finding := subagents.Finding{Severity: item.Severity, File: item.File, Line: item.Line,
		Claim: strings.TrimSpace(item.Claim), Resolution: status.ResolutionOpen}
	if item.Fixed {
		finding.Resolution = status.ResolutionFix
		finding.Reason = cmp.Or(strings.TrimSpace(item.Fix), "fixed by the reviewer")
	}
	return finding, nil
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
		if n > 0 && !equalWireReview(first, report) {
			return first, errors.New("parse review: trailing JSON content")
		}
		first, rest = report, strings.TrimSpace(tail)
	}
	return first, nil
}

func equalWireReview(a, b wireReview) bool {
	return a.Verdict == b.Verdict && (a.Findings == nil) == (b.Findings == nil) && slices.Equal(a.Findings, b.Findings)
}

// nextChunk splits off one fenced block or one JSON value; any other text is Markdown and runs to the end.
func nextChunk(text string) (chunk, rest string, err error) {
	if strings.HasPrefix(text, "```") {
		return fenced(text)
	}
	if !strings.HasPrefix(text, "{") {
		return text, "", nil
	}
	end := scanJSONObjectEnd(text)
	if end <= 0 {
		return text, "", nil // parseJSON reports the syntax error
	}
	return text[:end], text[end:], nil
}

func scanJSONObjectEnd(s string) int {
	depth := 0
	inStr := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			switch c {
			case '\\':
				i++
			case '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// fenced extracts one Markdown code fence, matching only standalone closing ``` lines.
func fenced(text string) (chunk, rest string, err error) {
	header, body, ok := strings.Cut(text, "\n")
	if !ok {
		return "", "", errors.New("parse review: incomplete code fence")
	}
	switch strings.ToLower(strings.TrimSpace(header)) {
	case "```", "```json", "```markdown", "```md":
	default:
		return "", "", errors.New("parse review: unsupported code fence")
	}
	for pos := 0; pos < len(body); {
		nl := strings.IndexByte(body[pos:], '\n')
		lineEnd, after := len(body), len(body)
		if nl >= 0 {
			lineEnd = pos + nl
			after = lineEnd + 1
		}
		if strings.TrimSpace(body[pos:lineEnd]) == "```" {
			return strings.TrimSpace(body[:pos]), body[after:], nil
		}
		pos = after
	}
	return "", "", errors.New("parse review: incomplete code fence")
}

func parseChunk(chunk string) (wireReview, error) {
	if strings.HasPrefix(chunk, "{") {
		return parseJSON(chunk)
	}
	return parseMarkdown(chunk)
}

func parseJSON(text string) (wireReview, error) {
	var report wireReview
	s := skipJSONWS(text)
	if !strings.HasPrefix(s, "{") {
		return report, errors.New("expected JSON object")
	}
	s = skipJSONWS(s[1:])
	if strings.HasPrefix(s, "}") {
		if skipJSONWS(s[1:]) != "" {
			return report, errors.New("trailing JSON content")
		}
		return report, nil
	}
	var seen uint8
	for {
		key, next, err := readJSONString(s)
		if err != nil {
			return report, err
		}
		s, err = expectColon(next)
		if err != nil {
			return report, err
		}
		s, seen, err = parseTopField(s, key, seen, &report)
		if err != nil {
			return report, err
		}
		var done bool
		s, done, err = stepObjectComma(s)
		if err != nil || done {
			return report, err
		}
	}
}

func parseTopField(s, key string, seen uint8, report *wireReview) (string, uint8, error) {
	switch {
	case strings.EqualFold(key, "findings"):
		if seen&1 != 0 {
			return "", seen, errors.New("invalid or duplicate JSON key")
		}
		next, findings, err := parseFindingsValue(s)
		report.Findings = findings
		return next, seen | 1, err
	case strings.EqualFold(key, "verdict"):
		if seen&2 != 0 {
			return "", seen, errors.New("invalid or duplicate JSON key")
		}
		val, next, err := readJSONString(s)
		report.Verdict = val
		return next, seen | 2, err
	default:
		return "", seen, fmt.Errorf("unknown JSON field %q", key)
	}
}

func parseFindingsValue(s string) (string, []wireFinding, error) {
	s = skipJSONWS(s)
	if strings.HasPrefix(s, "null") && (len(s) == 4 || isJSONDelim(s[4])) {
		return s[4:], nil, nil
	}
	if !strings.HasPrefix(s, "[") {
		return "", nil, errors.New("findings must be a JSON array")
	}
	s = skipJSONWS(s[1:])
	if strings.HasPrefix(s, "]") {
		return s[1:], []wireFinding{}, nil
	}
	out := make([]wireFinding, 0, 4)
	for {
		item, next, err := parseFindingObject(s)
		if err != nil {
			return "", nil, err
		}
		out = append(out, item)
		s = skipJSONWS(next)
		if strings.HasPrefix(s, "]") {
			return s[1:], out, nil
		}
		if !strings.HasPrefix(s, ",") {
			return "", nil, errors.New("expected ',' or ']' in findings array")
		}
		s = skipJSONWS(s[1:])
	}
}

func parseFindingObject(s string) (wireFinding, string, error) {
	var item wireFinding
	s = skipJSONWS(s)
	if !strings.HasPrefix(s, "{") {
		return item, "", errors.New("expected finding JSON object")
	}
	s = skipJSONWS(s[1:])
	if strings.HasPrefix(s, "}") {
		return item, s[1:], nil
	}
	var seen uint8
	for {
		key, next, err := readJSONString(s)
		if err != nil {
			return item, "", err
		}
		s, err = expectColon(next)
		if err != nil {
			return item, "", err
		}
		s, seen, err = parseFindingField(s, key, seen, &item)
		if err != nil {
			return item, "", err
		}
		s = skipJSONWS(s)
		if strings.HasPrefix(s, "}") {
			return item, s[1:], nil
		}
		if !strings.HasPrefix(s, ",") {
			return item, "", errors.New("expected ',' or '}' in finding object")
		}
		s = skipJSONWS(s[1:])
	}
}

func parseFindingField(s, key string, seen uint8, item *wireFinding) (string, uint8, error) {
	switch {
	case strings.EqualFold(key, "severity"):
		if seen&1 != 0 {
			return "", seen, errors.New("invalid or duplicate JSON key")
		}
		v, next, err := readJSONString(s)
		item.Severity = status.Severity(v)
		return next, seen | 1, err
	case strings.EqualFold(key, "file"):
		if seen&2 != 0 {
			return "", seen, errors.New("invalid or duplicate JSON key")
		}
		v, next, err := readJSONString(s)
		item.File = v
		return next, seen | 2, err
	case strings.EqualFold(key, "line"):
		if seen&4 != 0 {
			return "", seen, errors.New("invalid or duplicate JSON key")
		}
		n, next, err := readJSONInt(s)
		item.Line = n
		return next, seen | 4, err
	case strings.EqualFold(key, "claim"):
		if seen&8 != 0 {
			return "", seen, errors.New("invalid or duplicate JSON key")
		}
		v, next, err := readJSONString(s)
		item.Claim = v
		return next, seen | 8, err
	case strings.EqualFold(key, "fixed"):
		if seen&16 != 0 {
			return "", seen, errors.New("invalid or duplicate JSON key")
		}
		v, next, err := readJSONBool(s)
		item.Fixed = v
		return next, seen | 16, err
	case strings.EqualFold(key, "fix"):
		if seen&32 != 0 {
			return "", seen, errors.New("invalid or duplicate JSON key")
		}
		v, next, err := readJSONString(s)
		item.Fix = v
		return next, seen | 32, err
	default:
		return "", seen, fmt.Errorf("unknown finding field %q", key)
	}
}

func expectColon(s string) (string, error) {
	s = skipJSONWS(s)
	if !strings.HasPrefix(s, ":") {
		return "", errors.New("expected ':' after JSON key")
	}
	return skipJSONWS(s[1:]), nil
}

func stepObjectComma(s string) (string, bool, error) {
	s = skipJSONWS(s)
	if strings.HasPrefix(s, "}") {
		if skipJSONWS(s[1:]) != "" {
			return "", false, errors.New("trailing JSON content")
		}
		return "", true, nil
	}
	if !strings.HasPrefix(s, ",") {
		return "", false, errors.New("expected ',' or '}' in JSON object")
	}
	return skipJSONWS(s[1:]), false, nil
}

func readJSONString(s string) (string, string, error) {
	s = skipJSONWS(s)
	if len(s) < 2 || s[0] != '"' {
		return "", "", errors.New("expected JSON string")
	}
	hasEscape := false
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c < 0x20 {
			return "", "", errors.New("unescaped control character in JSON string")
		}
		if c == '"' {
			if !hasEscape {
				return s[1:i], s[i+1:], nil
			}
			var decoded string
			if err := json.Unmarshal([]byte(s[:i+1]), &decoded); err != nil {
				return "", "", err
			}
			return decoded, s[i+1:], nil
		}
		if c == '\\' {
			hasEscape = true
			i++
			if i >= len(s) || s[i] < 0x20 {
				return "", "", errors.New("invalid escape in JSON string")
			}
		}
	}
	return "", "", errors.New("unterminated JSON string")
}

func readJSONInt(s string) (int, string, error) {
	s = skipJSONWS(s)
	if s == "" {
		return 0, "", errors.New("expected JSON integer")
	}
	i := 0
	if s[i] == '-' {
		i++
	}
	start := i
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == start || (i-start > 1 && s[start] == '0') || (i < len(s) && !isJSONDelim(s[i])) {
		return 0, "", errors.New("invalid JSON integer")
	}
	n, err := strconv.Atoi(s[:i])
	if err != nil {
		return 0, "", err
	}
	return n, s[i:], nil
}

func readJSONBool(s string) (bool, string, error) {
	s = skipJSONWS(s)
	if rest, ok := strings.CutPrefix(s, "true"); ok && (rest == "" || isJSONDelim(rest[0])) {
		return true, rest, nil
	}
	if rest, ok := strings.CutPrefix(s, "false"); ok && (rest == "" || isJSONDelim(rest[0])) {
		return false, rest, nil
	}
	return false, "", errors.New("expected JSON boolean")
}

func skipJSONWS(s string) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\n' || s[i] == '\r' || s[i] == '\t') {
		i++
	}
	return s[i:]
}

func isJSONDelim(c byte) bool {
	return c == ',' || c == '}' || c == ']' || c == ' ' || c == '\n' || c == '\r' || c == '\t'
}

func parseMarkdown(text string) (wireReview, error) {
	report := wireReview{Findings: []wireFinding{}}
	lineNo := 0
	for raw := range strings.SplitSeq(text, "\n") {
		lineNo++
		line := markdownLine(raw)
		if line == "" {
			continue
		}
		if report.Verdict != "" {
			return report, fmt.Errorf("content after verdict on line %d", lineNo)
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
			return report, fmt.Errorf("line %d: %w", lineNo, err)
		}
		report.Findings = append(report.Findings, finding)
	}
	return report, nil
}

func markdownLine(line string) string {
	line = strings.TrimSpace(line)
	if strings.ContainsAny(line, "*`") {
		line = mdFormatReplacer.Replace(line)
	}
	line = strings.TrimSpace(strings.TrimLeft(line, "#"))
	for _, prefix := range []string{"- ", "* ", "+ "} {
		line = strings.TrimPrefix(line, prefix)
	}
	return line
}

func parseFindingLine(line string) (wireFinding, error) {
	sevTok, rest, ok := cutSpaceField(line)
	if !ok {
		return wireFinding{}, errors.New("expected SEVERITY file:line claim or VERDICT: SHIP|NEEDS_FIX")
	}
	sev, ok := parseMarkdownSeverity(sevTok)
	if !ok {
		return wireFinding{}, errors.New("expected SEVERITY file:line claim or VERDICT: SHIP|NEEDS_FIX")
	}
	locTok, claimRaw, ok := cutSpaceField(rest)
	if !ok {
		return wireFinding{}, errors.New("expected SEVERITY file:line claim or VERDICT: SHIP|NEEDS_FIX")
	}
	colon := strings.LastIndexByte(locTok, ':')
	if colon <= 0 || colon+1 >= len(locTok) || locTok[colon+1] < '1' || locTok[colon+1] > '9' {
		return wireFinding{}, errors.New("expected SEVERITY file:line claim or VERDICT: SHIP|NEEDS_FIX")
	}
	n, err := strconv.Atoi(locTok[colon+1:])
	if err != nil {
		return wireFinding{}, fmt.Errorf("invalid line number: %w", err)
	}
	claim := trimClaimPrefix(strings.TrimSpace(claimRaw))
	if claim == "" {
		return wireFinding{}, errors.New("expected SEVERITY file:line claim or VERDICT: SHIP|NEEDS_FIX")
	}
	return wireFinding{Severity: sev, File: locTok[:colon], Line: n, Claim: claim}, nil
}

func parseMarkdownSeverity(tok string) (status.Severity, bool) {
	tok = strings.TrimSuffix(tok, ":")
	tok = strings.TrimPrefix(tok, "[")
	tok = strings.TrimSuffix(tok, "]")
	sev := status.Severity(tok)
	return sev, sev.IsValid()
}

func cutSpaceField(s string) (field, rest string, ok bool) {
	s = strings.TrimLeft(s, " \t")
	i := strings.IndexAny(s, " \t")
	if i <= 0 {
		return "", "", false
	}
	return s[:i], strings.TrimLeft(s[i+1:], " \t"), true
}

func trimClaimPrefix(claim string) string {
	for _, prefix := range []string{"- ", "– ", "— ", ": "} {
		claim = strings.TrimPrefix(claim, prefix)
	}
	return claim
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
