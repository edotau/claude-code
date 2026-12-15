package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// resumeSession names the session a launch resumes and the model its transcript last ran on (under
// <config dir>/projects): -r/--resume <id>, or --continue's newest transcript for the current folder. Both are "" when
// args resume nothing; the model is "" when the transcript names none.
func resumeSession(args []string) (id, model string) {
	id, cont := resumeTarget(args)
	projects := filepath.Join(paths.ConfigDir(), "projects")
	var file string
	switch {
	case id != "":
		matches, _ := filepath.Glob(filepath.Join(projects, "*", id+".jsonl"))
		if len(matches) > 0 {
			file = matches[0]
		}
	case cont:
		file = newestTranscript(projects)
		id = strings.TrimSuffix(filepath.Base(file), ".jsonl")
	}
	if file == "" {
		return id, ""
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return id, ""
	}
	return id, lastAssistantModel(raw)
}

// resumeTarget reads -r/--resume <id> (or --resume=<id>) and -c/--continue; a bare -r opens Claude's picker: no id.
func resumeTarget(args []string) (id string, cont bool) {
	for i, a := range args {
		name, v, hasVal := strings.Cut(a, "=")
		switch name {
		case "-c", "--continue":
			cont = true
		case "-r", "--resume":
			if hasVal {
				id = v
			} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				id = args[i+1]
			}
		}
	}
	return id, cont
}

// hoistResumeOverrides moves a resume's --provider, --profile or --model out of the passthrough, so one written after
// the resume flag overrides the session's record like one written before it; a value set earlier is kept.
func hoistResumeOverrides(lf launchFlags) launchFlags {
	if id, cont := resumeTarget(lf.rest); id == "" && !cont {
		return lf
	}
	rest := make([]string, 0, len(lf.rest))
	for i := 0; i < len(lf.rest); i++ {
		name, value, hasValue := strings.Cut(lf.rest[i], "=")
		if name == "--" {
			rest = append(rest, lf.rest[i:]...)
			break
		}
		if name != "--provider" && name != "--profile" && name != "--model" {
			rest = append(rest, lf.rest[i])
			continue
		}
		if !hasValue && i+1 < len(lf.rest) {
			i++
			value = lf.rest[i]
		}
		switch {
		case name == "--provider" && lf.provider == "":
			lf.provider = route.ProviderID(value)
		case name == "--profile" && lf.profile == "":
			lf.profile = route.ProfileID(value)
		case name == "--model" && lf.model == "":
			lf.model, lf.window = string(route.ModelID(value).Normalize()), longContext(value)
		}
	}
	lf.rest = rest
	return lf
}

// newestTranscript is --continue's session: the most recent transcript of the current folder's project directory,
// which Claude Code names by the resolved working directory with every non-alphanumeric rune turned into "-".
func newestTranscript(projects string) string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = resolved
	}
	dir := filepath.Join(projects, strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, cwd))
	matches, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	var newest string
	var newestMod int64
	for _, m := range matches {
		if info, err := os.Stat(m); err == nil && info.ModTime().UnixNano() > newestMod {
			newest, newestMod = m, info.ModTime().UnixNano()
		}
	}
	return newest
}

// lastAssistantModel scans transcript lines from the end for the latest assistant message with a real model id.
func lastAssistantModel(raw []byte) string {
	lines := bytes.Split(raw, []byte("\n"))
	for _, line := range slices.Backward(lines) {
		if !bytes.Contains(line, []byte(`"assistant"`)) {
			continue
		}
		var entry struct {
			Type    string `json:"type"`
			Message struct {
				Model string `json:"model"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &entry) != nil || entry.Type != "assistant" {
			continue
		}
		if m := entry.Message.Model; m != "" && !strings.HasPrefix(m, "<") { // "<synthetic>" marks harness-made turns
			return m
		}
	}
	return ""
}

// confirmResumeRoute settles a resumed session whose transcript model names another provider than the agent's own:
// on a terminal it asks; yes (the default) resumes there, no resumes on the agent's provider under the model's plain
// id. Without a terminal it resumes where the transcript ran and says so.
func confirmResumeRoute(ctx context.Context, lf launchFlags, native route.ProviderID, in io.Reader, out io.Writer, tty bool) launchFlags {
	if !tty {
		fmt.Fprintf(out, "note: resuming on %s, where this session last ran %s\n", lf.modelProvider, lf.model)
		return lf
	}
	fmt.Fprintf(out, "This session last ran %s on %s. Resume there? [Y/n] ", lf.model, lf.modelProvider)
	answer, _ := bufio.NewReader(in).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(answer)); a == "" || a == "y" || a == "yes" {
		return lf
	}
	if reg, err := launchRegistry(ctx, lf.vaultPath); err == nil {
		if spec, ok := reg.Provider(lf.modelProvider); ok {
			lf.model = string(registry.CatalogModel(spec, route.ModelID(lf.model)))
		}
	}
	fmt.Fprintf(out, "resuming on %s as %s\n", native, lf.model)
	lf.modelProvider = ""
	return lf
}

// stdinTTY reports whether stdin is a terminal a person can answer on; /dev/null and pipes are not.
func stdinTTY() bool { return textx.IsTerminal(os.Stdin.Fd()) }
