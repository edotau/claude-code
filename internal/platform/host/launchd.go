package host

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

var ErrUnsupported = errors.New("operation unsupported on this platform")

type AgentPlist struct {
	Label                string
	ProgramArguments     []string
	EnvironmentVariables map[string]string
	WorkingDirectory     string
	RunAtLoad            bool
	KeepAlive            bool
	StandardOutPath      string
	StandardErrorPath    string
	StartInterval        int
}

type plistNode struct {
	XMLName  xml.Name
	Version  string      `xml:"version,attr,omitempty"`
	Text     string      `xml:",chardata"`
	Children []plistNode `xml:",any"`
}

func RenderPlist(p AgentPlist) ([]byte, error) {
	if !validPlistLabel(p.Label) {
		return nil, errors.New("launch agent label must be a nonempty filename component")
	}
	if len(p.ProgramArguments) == 0 || p.ProgramArguments[0] == "" {
		return nil, errors.New("launch agent requires a program argument")
	}
	if p.StartInterval < 0 {
		return nil, errors.New("launch agent start interval cannot be negative")
	}
	dict := plistNode{XMLName: xml.Name{Local: "dict"}}
	dict.add("Label", plistText("string", p.Label))
	dict.add("ProgramArguments", plistArguments(p.ProgramArguments))
	if len(p.EnvironmentVariables) > 0 {
		dict.add("EnvironmentVariables", plistEnvironment(p.EnvironmentVariables))
	}
	for _, entry := range []struct{ key, value string }{
		{"WorkingDirectory", p.WorkingDirectory},
		{"StandardOutPath", p.StandardOutPath},
		{"StandardErrorPath", p.StandardErrorPath},
	} {
		if entry.value != "" {
			dict.add(entry.key, plistText("string", entry.value))
		}
	}
	dict.add("RunAtLoad", plistText(strconv.FormatBool(p.RunAtLoad), ""))
	dict.add("KeepAlive", plistText(strconv.FormatBool(p.KeepAlive), ""))
	if p.StartInterval > 0 {
		dict.add("StartInterval", plistText("integer", strconv.Itoa(p.StartInterval)))
	}
	root := plistNode{XMLName: xml.Name{Local: "plist"}, Version: "1.0", Children: []plistNode{dict}}
	data, err := xml.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("render launch agent: %w", err)
	}
	const doctype = `<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">`
	// launchd rejects <true></true> as an invalid property list (plutil accepts it); encoding/xml cannot self-close.
	body := strings.NewReplacer("<true></true>", "<true/>", "<false></false>", "<false/>").Replace(string(data))
	return []byte(xml.Header + doctype + "\n" + body + "\n"), nil
}

// Invalid labels return no path rather than allowing traversal outside LaunchAgents.
func PlistPath(home, label string) string {
	if !validPlistLabel(label) {
		return ""
	}
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

func Bootout(ctx context.Context, domain, plistPath string) error {
	return runLaunchctl(ctx, "bootout", domain, plistPath)
}

func Bootstrap(ctx context.Context, domain, plistPath string) error {
	return runLaunchctl(ctx, "bootstrap", domain, plistPath)
}

// Loaded reports whether launchd knows the service target (for example gui/501/<label>).
func Loaded(ctx context.Context, target string) bool {
	return validTarget(target) && launchctl(ctx, "print", target) == nil
}

// Kickstart starts the loaded service target in its own domain; kill first stops a running instance.
func Kickstart(ctx context.Context, target string, kill bool) error {
	if !validTarget(target) {
		return errors.New("launchctl kickstart requires a service target, not options")
	}
	if kill {
		return launchctl(ctx, "kickstart", "-k", target)
	}
	return launchctl(ctx, "kickstart", target)
}

func validTarget(target string) bool {
	return target != "" && !strings.HasPrefix(target, "-")
}

func runLaunchctl(ctx context.Context, operation, domain, plistPath string) error {
	if domain == "" || plistPath == "" || strings.HasPrefix(domain, "-") || strings.HasPrefix(plistPath, "-") {
		return errors.New("launchctl requires a domain and plist path, not options")
	}
	return launchctl(ctx, operation, domain, plistPath)
}

func launchctl(ctx context.Context, args ...string) error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("launchctl on %s: %w", runtime.GOOS, ErrUnsupported)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	operation := args[0]
	cmd := exec.CommandContext(ctx, "launchctl", args...)
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("launchctl %s: %w", operation, err)
	}
	return nil
}

func validPlistLabel(label string) bool {
	return label != "" && !strings.ContainsAny(label, "/\\\x00") && filepath.Base(label) == label
}

func (n *plistNode) add(key string, value plistNode) {
	n.Children = append(n.Children, plistText("key", key), value)
}

func plistText(kind, value string) plistNode {
	return plistNode{XMLName: xml.Name{Local: kind}, Text: value}
}

func plistArguments(args []string) plistNode {
	node := plistNode{XMLName: xml.Name{Local: "array"}}
	for _, arg := range args {
		node.Children = append(node.Children, plistText("string", arg))
	}
	return node
}

func plistEnvironment(env map[string]string) plistNode {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	node := plistNode{XMLName: xml.Name{Local: "dict"}}
	for _, key := range keys {
		node.add(key, plistText("string", env[key]))
	}
	return node
}
