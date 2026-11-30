package helptext

import (
	"flag"
	"slices"
	"strings"
)

// Flag describes a completable flag without its leading dashes.
type Flag struct {
	Name   string
	IsBool bool
	Hidden bool // registered, parsed and completable once a prefix is typed; omitted at an empty prefix
	Values func() []string
}

// Node describes a verb or subcommand and its completion domains.
type Node struct {
	Sub   map[string]*Node  // Subcommand nodes keyed by literal word.
	Flags []Flag            // This node's own flags.
	Args  []func() []string // Positional domains in order; nil entries have no domain.
	Rest  func() []string   // Domain beyond Args; nil means free text.
}

// Verb is the command metadata used for top-level completion.
type Verb struct {
	Name   string
	Hidden bool
}

// Engine completes words using command metadata without dispatching commands.
type Engine struct {
	Tree    func() map[string]*Node
	Resolve func(string) (string, bool)
	Verbs   func() []Verb
}

// noComplete suppresses native launcher flags only before an in-process subword is selected.
var noComplete = map[string]bool{
	"codex": true, "copilot": true, "opencode": true, "gemini": true, "claude": true, "pi": true,
}

// knownPath separates the canonical command path from already-typed flags, values and positionals.
func (e Engine) knownPath(words []string) (path []string, node *Node, rest []string) {
	if len(words) == 0 {
		return nil, nil, words
	}
	name, ok := e.Resolve(words[0])
	if !ok {
		return nil, nil, words
	}
	n := e.Tree()[name]
	if n == nil {
		n = &Node{}
	}
	path = []string{name}
	i := 1
	for i < len(words) && n.Sub != nil {
		next, ok := n.Sub[words[i]]
		if !ok {
			break
		}
		n, path = next, append(path, words[i])
		i++
	}
	return path, n, words[i:]
}

// flagLookup resolves node-local flags, excluding flags owned by a bare launcher.
func flagLookup(path []string, node *Node, flagWord string) (Flag, bool) {
	if node == nil || len(path) == 1 && noComplete[path[0]] {
		return Flag{}, false
	}
	name := strings.TrimLeft(flagWord, "-")
	for _, f := range node.Flags {
		if f.Name == name {
			return f, true
		}
	}
	return Flag{}, false
}

func flagIsBool(path []string, node *Node, flagWord string) bool {
	f, ok := flagLookup(path, node, flagWord)
	return ok && f.IsBool
}

// flagValues returns nil for boolean, unknown or domainless flags.
func flagValues(path []string, node *Node, flagWord string) []string {
	f, ok := flagLookup(path, node, flagWord)
	if !ok || f.IsBool || f.Values == nil {
		return nil
	}
	return f.Values()
}

// remainingFlags sorts node-local flags and removes already-typed flags.
func remainingFlags(path []string, node *Node, rest []string) []string {
	if node == nil || len(path) == 1 && noComplete[path[0]] {
		return nil
	}
	var out []string
	for _, f := range node.Flags {
		out = append(out, "--"+f.Name)
	}
	slices.Sort(out)
	return slices.DeleteFunc(out, func(f string) bool { return typedFlag(rest, f) })
}

// typedFlag reports whether a word in rest is flag f in bare or --flag=value form.
func typedFlag(rest []string, f string) bool {
	return slices.ContainsFunc(rest, func(w string) bool { return w == f || strings.HasPrefix(w, f+"=") })
}

// positionalInfo counts satisfied positional slots, skipping values consumed by non-boolean flags.
func positionalInfo(path []string, node *Node, rest []string) (count int) {
	for i := 0; i < len(rest); i++ {
		w := rest[i]
		if !strings.HasPrefix(w, "-") {
			count++
			continue
		}
		if strings.Contains(w, "=") {
			continue
		}
		if !flagIsBool(path, node, w) && i+1 < len(rest) && !strings.HasPrefix(rest[i+1], "-") {
			i++
		}
	}
	return count
}

// positionalDomain uses Rest for slots beyond Args; nil leaves completion to the shell.
func positionalDomain(node *Node, i int) func() []string {
	if node == nil {
		return nil
	}
	if i < len(node.Args) {
		return node.Args[i]
	}
	return node.Rest
}

// topLevelCandidates includes hidden commands only once a nonempty prefix has narrowed intent.
func (e Engine) topLevelCandidates(cur string) []string {
	var cands []string
	for _, c := range e.Verbs() {
		if c.Hidden && cur == "" {
			continue
		}
		cands = append(cands, c.Name)
	}
	return append(cands, "help")
}

// Candidates completes shell words after the binary name; the last word is the partial word.
func (e Engine) Candidates(words []string) []string {
	cur := ""
	if len(words) > 0 {
		cur = words[len(words)-1]
		words = words[:len(words)-1]
	}
	cur, words, split := rejoinInlineFlag(cur, words)
	path, node, rest := e.knownPath(words)
	if strings.HasPrefix(cur, "-") && strings.Contains(cur, "=") {
		out := inlineFlagCandidates(path, node, cur)
		if split {
			for i, c := range out {
				_, out[i], _ = strings.Cut(c, "=")
			}
		}
		return out
	}
	var out []string
	for _, c := range e.nextCompletionCandidates(path, node, rest, cur) {
		if strings.HasPrefix(c, cur) {
			out = append(out, c)
		}
	}
	return out
}

// rejoinInlineFlag undoes bash's split of `--flag=val` into `--flag`, `=`, `val`; split reports it did.
func rejoinInlineFlag(cur string, words []string) (string, []string, bool) {
	n := len(words)
	if cur == "=" && n > 0 && strings.HasPrefix(words[n-1], "-") {
		return words[n-1] + "=", words[:n-1], true
	}
	if n >= 2 && words[n-1] == "=" && strings.HasPrefix(words[n-2], "-") {
		return words[n-2] + "=" + cur, words[:n-2], true
	}
	return cur, words, false
}

func (e Engine) nextCompletionCandidates(path []string, node *Node, rest []string, cur string) []string {
	switch {
	case len(rest) > 0 && strings.HasPrefix(rest[len(rest)-1], "-") && !strings.Contains(rest[len(rest)-1], "=") &&
		!strings.HasPrefix(cur, "-") && !flagIsBool(path, node, rest[len(rest)-1]):
		return flagValues(path, node, rest[len(rest)-1])
	case len(path) == 0 && len(rest) == 0:
		return e.topLevelCandidates(cur)
	case strings.HasPrefix(cur, "-"):
		return visibleFlags(path, node, rest, cur)
	default:
		return positionAwareCandidates(path, node, rest, cur)
	}
}

func inlineFlagCandidates(path []string, node *Node, cur string) []string {
	name, valPrefix, _ := strings.Cut(cur, "=")
	var out []string
	for _, v := range flagValues(path, node, name) {
		if strings.HasPrefix(v, valPrefix) {
			out = append(out, name+"="+v)
		}
	}
	return out
}

// positionAwareCandidates combines subwords, positional domains and applicable remaining flags.
func positionAwareCandidates(path []string, node *Node, rest []string, cur string) []string {
	i := positionalInfo(path, node, rest)
	var cands []string
	if i == 0 && node != nil {
		subs := make([]string, 0, len(node.Sub))
		for w := range node.Sub {
			subs = append(subs, w)
		}
		slices.Sort(subs)
		cands = append(cands, subs...)
	}
	domain := positionalDomain(node, i)
	if domain != nil {
		cands = append(cands, domain()...)
	}
	if domain == nil || (cur == "" && i > 0) {
		cands = append(cands, visibleFlags(path, node, rest, cur)...)
	}
	return cands
}

// visibleFlags is the untyped flags; an empty prefix omits plumbing flags, a typed one still completes them.
func visibleFlags(path []string, node *Node, rest []string, cur string) []string {
	flags := remainingFlags(path, node, rest)
	if node == nil || cur != "" && cur != "-" && cur != "--" {
		return flags
	}
	hidden := map[string]bool{}
	for _, f := range node.Flags {
		hidden["--"+f.Name] = f.Hidden
	}
	return slices.DeleteFunc(flags, func(name string) bool { return hidden[name] })
}

// Plain is a free-text flag.
func Plain(name string) Flag { return Flag{Name: name} }

// BoolFlag is a flag that takes no value.
func BoolFlag(name string) Flag { return Flag{Name: name, IsBool: true} }

// ValuedFlag is a flag whose value comes from values.
func ValuedFlag(name string, values func() []string) Flag { return Flag{Name: name, Values: values} }

// FlagsOf lists fs's flags for completion; values maps a flag to its domain, else "format" completes text|json.
func FlagsOf(fs *flag.FlagSet, values map[string]func() []string) []Flag {
	var out []Flag
	fs.VisitAll(func(f *flag.Flag) {
		b, isBool := f.Value.(interface{ IsBoolFlag() bool })
		v, named := values[f.Name]
		switch {
		case internalFlag(f):
			out = append(out, Flag{Name: f.Name, IsBool: isBool && b.IsBoolFlag(), Hidden: true})
		case isBool && b.IsBoolFlag():
			out = append(out, BoolFlag(f.Name))
		case f.Name == "format" && !named:
			out = append(out, CompletionFormatFlag())
		default:
			out = append(out, Flag{Name: f.Name, Values: v})
		}
	})
	return out
}

// CompletionFormatFlag is the shared --format text|json flag.
func CompletionFormatFlag() Flag {
	return ValuedFlag("format", func() []string { return []string{Text, JSON} })
}
