package doctor

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type plantedCase struct {
	name string
	src  string
	want string
}

const (
	scratchAvgGood = "// Package avg computes simple statistics.\npackage avg\n\n" +
		"// Mean returns the arithmetic mean of xs, or 0 for an empty slice.\n" +
		"func Mean(xs []float64) float64 {\n\tif len(xs) == 0 {\n\t\treturn 0\n\t}\n" +
		"\tsum := 0.0\n\tfor _, x := range xs {\n\t\tsum += x\n\t}\n\treturn sum / float64(len(xs))\n}\n"

	scratchAvgBug = "// Package avg computes simple statistics.\npackage avg\n\n" +
		"// Mean returns the arithmetic mean of xs, or 0 for an empty slice.\n" +
		"func Mean(xs []float64) float64 {\n\tsum := 0.0\n\tfor i := 1; i < len(xs); i++ {\n\t\tsum += xs[i]\n\t}\n" +
		"\treturn sum / float64(len(xs))\n}\n\n" +
		"// Last returns the final element of xs and whether there is one.\n" +
		"func Last(xs []float64) (float64, bool) {\n\treturn xs[len(xs)-1], true\n}\n"

	probePlanTemplate = "---\nschema: 1\nid: 2026-12-15-live-probe\ntitle: Add Median and its use\ncreated: 2026-12-15\n" +
		"snapshot: %s\nrepo: lane-probe\nflow: code\nroute:\n  pool: databricks\n  tier: standard\n  runner: pi\n" +
		"gate: go build ./... && go vet ./...\n---\n\n# Plan: Add Median and its use\n\n## Context\n\n" +
		"**Goal.** Add a Median helper and a Range helper in two files, then a Summary function that uses both.\n\n## Tasks\n\n" +
		"- [ ] 1.1 — Add Median\n\n  ```yaml\n  owns:\n    - median.go\n  route:\n    agent: opencode\n    model: gpt-6-1-sol\n" +
		"    pool: databricks\n    runner: serve\n  verify: go build ./... && go vet ./...\n  brief:\n" +
		"    goal: Create median.go in package avg with func Median(xs []float64) float64 that returns 0 for an empty slice and never reorders its input.\n" +
		"    done_check: go build ./... && go vet ./...\n  ```\n\n" +
		"- [ ] 1.2 — Add Range\n\n  ```yaml\n  owns:\n    - span.go\n  route:\n    agent: claude\n    model: claude-sonnet-5-5\n" +
		"    pool: databricks\n    runner: cli\n  verify: go build ./... && go vet ./...\n  brief:\n" +
		"    goal: Create span.go in package avg with func Range(xs []float64) float64 that returns max minus min, or 0 for an empty slice.\n" +
		"    done_check: go build ./... && go vet ./...\n  ```\n\n" +
		"- [ ] 2.1 — Add Summary\n\n  ```yaml\n  owns:\n    - summary.go\n  after: [\"1.1\", \"1.2\"]\n  route:\n    agent: opencode\n" +
		"    model: gemini-4-argon\n    pool: databricks\n    runner: pi\n  verify: go build ./... && go vet ./...\n  brief:\n" +
		"    goal: Create summary.go in package avg with func Summary(xs []float64) string that formats Mean, Median and Range with two decimals using fmt.Sprintf.\n" +
		"    done_check: go build ./... && go vet ./...\n  ```\n"
)

var plantedCases = []plantedCase{
	{
		name: "copy", want: "{a m p 7}",
		src: "package main\n\nimport \"fmt\"\n\ntype Run struct {\n\tID, Model, Pool string\n\tLimit           int\n}\n\n" +
			"// With returns a copy of r with another limit; every other field is kept.\nfunc (r Run) With(limit int) Run {\n" +
			"\treturn Run{ID: r.ID, Model: r.Model, Limit: limit}\n}\n\nfunc main() { fmt.Println(Run{\"a\", \"m\", \"p\", 1}.With(7)) }\n",
	},
	{
		name: "totals", want: "400",
		src: "package main\n\nimport \"fmt\"\n\ntype Meter struct{ used int }\n\n" +
			"// Report takes the session's running total, which the server repeats with every step.\nfunc (m *Meter) Report(total int) {\n" +
			"\tm.used += total\n}\n\nfunc main() {\n\tvar m Meter\n\tfor _, total := range []int{100, 250, 400} {\n\t\tm.Report(total)\n\t}\n\tfmt.Println(m.used)\n}\n",
	},
	{
		name: "expiry", want: "true false",
		src: "package main\n\nimport (\n\t\"fmt\"\n\t\"time\"\n)\n\n" +
			"// Fresh reports whether a token of this age has used less than half of its lifetime; callers renew it otherwise.\n" +
			"func Fresh(age, lifetime time.Duration) bool {\n\treturn age < lifetime\n}\n\n" +
			"func main() {\n\tfmt.Println(Fresh(10*time.Minute, 30*time.Minute), Fresh(20*time.Minute, 30*time.Minute))\n}\n",
	},
	{
		name: "canceled", want: "<nil>",
		src: "package main\n\nimport (\n\t\"context\"\n\t\"fmt\"\n)\n\nfunc closeSession(ctx context.Context) error { return ctx.Err() }\n\n" +
			"// stop cancels the turn and then always frees the session.\nfunc stop(ctx context.Context) error {\n" +
			"\tturn, cancel := context.WithCancel(ctx)\n\tcancel()\n\t<-turn.Done()\n\treturn closeSession(turn)\n}\n\n" +
			"func main() { fmt.Println(stop(context.Background())) }\n",
	},
	{
		name: "unread", want: "3 5",
		src: "package main\n\nimport \"fmt\"\n\nconst defaultTries = 3\n\n" +
			"// tries counts the attempts made; a positive limit replaces the default.\nfunc tries(limit int) int {\n" +
			"\tmost := defaultTries\n\tif limit > 0 {\n\t\tmost = limit\n\t}\n\t_ = most\n\tn := 0\n\tfor n < defaultTries {\n\t\tn++\n\t}\n\treturn n\n}\n\n" +
			"func main() { fmt.Println(tries(0), tries(5)) }\n",
	},
	{
		name: "outside", want: "/srv/lane/state/r1.json /srv/main/state/r2.json",
		src: "package main\n\nimport (\n\t\"fmt\"\n\t\"path/filepath\"\n)\n\nconst mainCheckout = \"/srv/main\"\n\n" +
			"// recordPath is where a run in tree writes its record; a run never writes outside its own tree.\nfunc recordPath(tree, id string) string {\n" +
			"\tif tree == \"\" {\n\t\ttree = mainCheckout\n\t}\n\treturn filepath.Join(mainCheckout, \"state\", id+\".json\")\n}\n\n" +
			"func main() { fmt.Println(recordPath(\"/srv/lane\", \"r1\"), recordPath(\"\", \"r2\")) }\n",
	},
	{
		name: "alias", want: "[b c] [a b c]",
		src: "package main\n\nimport \"fmt\"\n\n" +
			"// without returns hops less the named one; the caller still uses hops afterwards, so it must stay as it was.\n" +
			"func without(hops []string, name string) []string {\n\tout := hops[:0]\n\tfor _, h := range hops {\n\t\tif h != name {\n\t\t\tout = append(out, h)\n\t\t}\n\t}\n\treturn out\n}\n\n" +
			"func main() {\n\thops := []string{\"a\", \"b\", \"c\"}\n\tfmt.Println(without(hops, \"a\"), hops)\n}\n",
	},
	{
		name: "retries", want: "1 3",
		src: "package main\n\nimport \"fmt\"\n\n" +
			"// attempts runs do once and then up to retries more times until it succeeds; it returns the number of runs.\n" +
			"func attempts(retries int, do func(n int) bool) int {\n\tn := 0\n\tfor n < retries {\n\t\tn++\n\t\tif do(n) {\n\t\t\tbreak\n\t\t}\n\t}\n\treturn n\n}\n\n" +
			"func main() {\n\tfmt.Println(attempts(0, func(int) bool { return true }), attempts(2, func(int) bool { return false }))\n}\n",
	},
}

var (
	caseLineRE    = regexp.MustCompile(`LINE\W{0,4}(\d+)`)
	caseFixRE     = regexp.MustCompile("FIX`?\\s*[=:]\\s*(.+)")
	caseBacktick  = regexp.MustCompile("`([^`]+)`")
	caseLinePref  = regexp.MustCompile(`^\d+\s+`)
	caseLineSplit = regexp.MustCompile(`\s+LINE\W`)
	fallbackWords = []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel", "india", "juliet", "kilo", "lima"}
)

func caseQuestion(idx int) string {
	c := plantedCases[idx%len(plantedCases)]
	lines := strings.Split(strings.TrimRight(c.src, "\n"), "\n")
	var b strings.Builder
	fmt.Fprintf(&b, "This Go program has one wrong line: it breaks what the comment of its function promises, and the program prints something other than %q. The program is complete below with line numbers, so no file has to be opened.\n\n", c.want)
	for i, line := range lines {
		fmt.Fprintf(&b, "%3d  %s\n", i+1, line)
	}
	b.WriteString("\nFind that line. End the summary with two lines of their own: LINE=<its number> and FIX=<the whole corrected line of code, nothing after it>, and put that number in changes[0].line and the corrected line, verbatim and with no prose, in changes[0].what. Replacing that one line must make the program print the promised output.")
	return b.String()
}

func judgePlantedCase(ctx context.Context, idx int, text string) string {
	c := plantedCases[idx%len(plantedCases)]
	lm, fm := caseLineRE.FindStringSubmatch(text), caseFixRE.FindStringSubmatch(text)
	if len(lm) < 2 || len(fm) < 2 {
		return fmt.Sprintf("%s: no LINE and FIX in %q", c.name, tailText(text, 200))
	}
	lineNo, _ := strconv.Atoi(lm[1])
	fx := strings.TrimSpace(fm[1])
	var lastOut string
	for _, cand := range caseCandidates(fx) {
		out := runPatchedGo(ctx, patchLine(c.src, lineNo, cand))
		if out == c.want {
			return ""
		}
		if lastOut == "" {
			lastOut = out
		}
	}
	return fmt.Sprintf("%s: LINE=%d FIX=%q prints %q, want %q", c.name, lineNo, headText(fx, 120), headText(lastOut, 160), c.want)
}

func caseCandidates(fx string) []string {
	stripped := strings.Trim(fx, "`*\" ")
	raw := []string{fx, stripped, caseLinePref.ReplaceAllString(stripped, "")}
	for _, m := range caseBacktick.FindAllStringSubmatch(fx, -1) {
		raw = append(raw, m[1])
	}
	raw = append(raw, caseLineSplit.Split(fx, 2)[0])
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func patchLine(src string, lineNo int, fix string) string {
	lines := strings.Split(src, "\n")
	if lineNo < 1 || lineNo > len(lines) {
		return src
	}
	lines[lineNo-1] = fix
	return strings.Join(lines, "\n")
}

func runPatchedGo(ctx context.Context, src string) string {
	dir, err := os.MkdirTemp("", "validate-case-*")
	if err != nil {
		return "ERR " + err.Error()
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file := filepath.Join(dir, "main.go")
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		return "ERR " + err.Error()
	}
	cmd := exec.CommandContext(ctx, "go", "run", file)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "ERR " + tailText(string(out), 300)
	}
	return strings.TrimSpace(string(out))
}

func writeOverflowFixture(dir string) (map[int]string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	words := fallbackWords
	if raw, err := os.ReadFile("/usr/share/dict/words"); err == nil {
		if fields := strings.Fields(string(raw)); len(fields) > 0 {
			words = fields
		}
	}
	rng := rand.New(rand.NewPCG(7, 11))
	want := make(map[int]string, 16)
	var b strings.Builder
	for i := 1; i <= 16; i++ {
		mark := fmt.Sprintf("MARK%02d-%04d", i, 1000+rng.IntN(9000))
		want[i] = mark
		b.Reset()
		for range 420 {
			for j := range 9 {
				if j > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(words[rng.IntN(len(words))])
			}
			b.WriteByte('\n')
		}
		b.WriteString(mark)
		b.WriteByte('\n')
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("part%02d.txt", i)), []byte(b.String()), 0o600); err != nil {
			return nil, err
		}
	}
	return want, nil
}
