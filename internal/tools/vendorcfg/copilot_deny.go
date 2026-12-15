package vendorcfg

import (
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/platform/shell"
)

// CopilotDeny holds the deny rules of a --deny-tool/--deny-url flag list for in-process permission checks.
type CopilotDeny struct {
	shell  []string
	write  []string
	read   []string
	mcp    []string
	urls   []string
	anyW   bool
	anyR   bool
	anyURL bool
}

// ParseCopilotDeny reads the --deny-tool and --deny-url pairs MapClaudeToCopilotFlags emits.
func ParseCopilotDeny(flags []string) CopilotDeny {
	var d CopilotDeny
	for i := 0; i+1 < len(flags); i++ {
		switch flags[i] {
		case "--deny-tool":
			d.addTool(flags[i+1])
		case "--deny-url":
			d.urls = append(d.urls, flags[i+1])
		case "--deny-all-urls":
			d.anyURL = true
		}
	}
	return d
}

func (d *CopilotDeny) addTool(val string) {
	kind, arg, hasArg := strings.Cut(val, "(")
	arg = strings.TrimSuffix(arg, ")")
	switch {
	case kind == "shell" && hasArg:
		d.shell = append(d.shell, arg)
	case kind == "write" && hasArg:
		d.write = append(d.write, arg)
	case kind == "write":
		d.anyW = true
	case kind == "read" && hasArg:
		d.read = append(d.read, arg)
	case kind == "read":
		d.anyR = true
	case kind != "" && kind != "shell":
		d.mcp = append(d.mcp, val)
	}
}

// Empty reports whether no rule was parsed.
func (d CopilotDeny) Empty() bool {
	return len(d.shell)+len(d.write)+len(d.read)+len(d.mcp)+len(d.urls) == 0 && !d.anyW && !d.anyR && !d.anyURL
}

// DeniesShell reports whether the command line, or any of its segments, matches a shell deny rule.
func (d CopilotDeny) DeniesShell(line string) bool {
	if len(d.shell) == 0 {
		return false
	}
	cands := []string{normalizeShell(strings.Fields(line))}
	if segs, err := shell.SplitSegments(line); err == nil {
		for _, s := range segs {
			cands = append(cands, normalizeShell(s.Words))
		}
	}
	for _, rule := range d.shell {
		for _, c := range cands {
			if c != "" && shellRuleHits(rule, c) {
				return true
			}
		}
	}
	return false
}

func normalizeShell(words []string) string {
	if len(words) > 1 && words[0] == "rtk" {
		words = words[1:]
		if len(words) > 1 && words[0] == "bypass" {
			words = words[1:]
		}
	}
	return strings.Join(words, " ")
}

func shellRuleHits(rule, cmd string) bool {
	prefix, isPrefix := strings.CutSuffix(rule, ":*")
	if !isPrefix {
		return strings.Join(strings.Fields(rule), " ") == cmd
	}
	prefix = strings.Join(strings.Fields(prefix), " ")
	return cmd == prefix || strings.HasPrefix(cmd, prefix+" ")
}

// DeniesWrite reports whether a write to path is denied.
func (d CopilotDeny) DeniesWrite(path string) bool { return d.anyW || pathHits(d.write, path) }

// DeniesRead reports whether a read of path is denied.
func (d CopilotDeny) DeniesRead(path string) bool { return d.anyR || pathHits(d.read, path) }

func pathHits(rules []string, path string) bool {
	if path == "" {
		return false
	}
	for _, r := range rules {
		dir := strings.TrimSuffix(strings.TrimSuffix(r, "**"), "/")
		if ok, _ := filepath.Match(r, path); ok || path == dir || strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}

// DeniesMCP reports whether server or server(tool) is denied.
func (d CopilotDeny) DeniesMCP(server, tool string) bool {
	for _, r := range d.mcp {
		if r == server || r == server+"("+tool+")" {
			return true
		}
	}
	return false
}

// DeniesURL reports whether the URL falls under a denied host or prefix.
func (d CopilotDeny) DeniesURL(raw string) bool {
	if d.anyURL {
		return true
	}
	target := stripScheme(raw)
	for _, r := range d.urls {
		rule := stripScheme(r)
		host, _, _ := strings.Cut(target, "/")
		if rule != "" && (strings.HasPrefix(target, rule) || host == rule || strings.HasSuffix(host, "."+rule)) {
			return true
		}
	}
	return false
}

func stripScheme(u string) string {
	if _, rest, ok := strings.Cut(u, "://"); ok {
		return rest
	}
	return u
}
