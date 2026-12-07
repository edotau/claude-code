package memo

import "strings"

// Report is the body of a memory/reports note: one section per field, in Sections order.
type Report struct {
	Question string `json:"question"`
	Method   string `json:"method"`
	Findings string `json:"findings"`
	Evidence string `json:"evidence"`
	Verdict  string `json:"verdict"`
}

// Sections returns the section headings a report carries, in order.
func (Report) Sections() []string {
	return []string{"Question", "Method", "Findings", "Evidence", "Verdict"}
}

// Render writes one level-two section per field; an empty field keeps its heading so the shape stays visible.
func (r Report) Render() string {
	var b strings.Builder
	for i, text := range []string{r.Question, r.Method, r.Findings, r.Evidence, r.Verdict} {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString("## ")
		b.WriteString(r.Sections()[i])
		b.WriteByte('\n')
		if text = strings.TrimSpace(text); text != "" {
			b.WriteString("\n" + text + "\n")
		}
	}
	return b.String()
}

// MissingIn names the Sections headings body lacks; heading level and letter case do not matter.
func (r Report) MissingIn(body string) []string {
	have := map[string]bool{}
	for line := range strings.SplitSeq(body, "\n") {
		if title := strings.TrimLeft(line, "#"); title != line {
			have[strings.ToLower(strings.TrimSpace(title))] = true
		}
	}
	var missing []string
	for _, s := range r.Sections() {
		if !have[strings.ToLower(s)] {
			missing = append(missing, s)
		}
	}
	return missing
}
