package plan

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// Serialize projections in this process; the run owner coordinates cross-process plan edits.
var tickMu sync.Mutex

// Tick marks running when both strings are empty, canceled with a reason, otherwise done with a commit SHA.
func Tick(path, taskID, sha, strikeReason string) error {
	if err := validateMarks(sha, strikeReason); err != nil {
		return err
	}
	tickMu.Lock()
	defer tickMu.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	doc, err := Parse(path, raw)
	if err != nil {
		return err
	}
	newline := "\n"
	if strings.Contains(string(raw), "\r\n") {
		newline = "\r\n"
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	lines, err = projectTask(doc, lines, taskID, sha, strikeReason)
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(path, []byte(strings.Join(lines, newline)), info.Mode().Perm())
}

func validateMarks(sha, strikeReason string) error {
	if strings.ContainsAny(sha+strikeReason, "\r\n") {
		return errors.New("tick: marks must fit on one line")
	}
	if sha != "" && strikeReason != "" {
		return errors.New("tick: choose a SHA or a cancellation reason")
	}
	if sha != "" && !trailingSHA.MatchString(" ("+sha+")") {
		return errors.New("tick: invalid commit SHA")
	}
	return nil
}

func projectTask(doc PlanDoc, lines []string, taskID, sha, reason string) ([]string, error) {
	for _, t := range doc.Tasks {
		if string(t.ID) != taskID {
			continue
		}
		if !t.checkbox {
			return tickBlock(lines, t, sha, reason)
		}
		lines[t.Line-1] = tickLine(lines[t.Line-1], sha, reason)
		return lines, nil
	}
	return nil, fmt.Errorf("tick: task %q not found", taskID)
}

func tickLine(line, sha, reason string) string {
	m := checkbox.FindStringSubmatch(line)
	body := strings.ReplaceAll(m[4], " — IN_PROGRESS", "")
	if start := strings.Index(body, "~~"); start >= 0 {
		if end := strings.LastIndex(body, "~~"); end > start {
			body = body[start+2 : end]
		}
	}
	body = strings.TrimSpace(trailingSHA.ReplaceAllString(body, ""))
	switch {
	case reason != "":
		return m[1] + "x" + m[3] + "~~" + body + "~~ (" + reason + ")"
	case sha != "":
		return m[1] + "x" + m[3] + body + " (" + sha + ")"
	default:
		return m[1] + " " + m[3] + body + " — IN_PROGRESS"
	}
}

func tickBlock(lines []string, t Task, sha, reason string) ([]string, error) {
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(strings.Join(lines[t.blockStart:t.blockEnd-1], "\n")), &node); err != nil {
		return nil, err
	}
	for _, n := range taskNodes(&node, false) {
		var candidate Task
		if err := n.Decode(&candidate); err != nil {
			return nil, err
		}
		if candidate.ID != t.ID {
			continue
		}
		value := "running"
		if sha != "" {
			value = "passed"
		}
		if reason != "" {
			value = "canceled"
		}
		setField(n, "status", value)
		setField(n, "sha", sha)
		setField(n, "reason", reason)
	}
	raw, err := yaml.Marshal(&node)
	if err != nil {
		return nil, err
	}
	out := append([]string(nil), lines[:t.blockStart]...)
	out = append(out, strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")...)
	return append(out, lines[t.blockEnd-1:]...), nil
}

func setField(n *yaml.Node, key, value string) {
	for i := 0; i < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			n.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
			return
		}
	}
	n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
}
