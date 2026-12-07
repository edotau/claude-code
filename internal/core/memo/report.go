package memo

import "strings"

// Report is the body of a memory/reports note: one section per field, in ReportSections order.
type Report struct {
	Question string `json:"question"`
	Method   string `json:"method"`
	Findings string `json:"findings"`
	Evidence string `json:"evidence"`
	Verdict  string `json:"verdict"`
}

// ReportSections returns the section headings a report carries, in order.
func ReportSections() []string {
	return []string{"Question", "Method", "Findings", "Evidence", "Verdict"}
}

// Render writes one level-two section per field; an empty field keeps its heading so the shape stays visible.
func (r Report) Render() string {
	var b strings.Builder
	for i, text := range []string{r.Question, r.Method, r.Findings, r.Evidence, r.Verdict} {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString("## " + ReportSections()[i] + "\n")
		if text = strings.TrimSpace(text); text != "" {
			b.WriteString("\n" + text + "\n")
		}
	}
	return b.String()
}

// MissingSections names the ReportSections headings body lacks; heading level and letter case do not matter.
func MissingSections(body string) []string {
	have := map[string]bool{}
	for line := range strings.SplitSeq(body, "\n") {
		if title := strings.TrimLeft(line, "#"); title != line {
			have[strings.ToLower(strings.TrimSpace(title))] = true
		}
	}
	var missing []string
	for _, s := range ReportSections() {
		if !have[strings.ToLower(s)] {
			missing = append(missing, s)
		}
	}
	return missing
}
