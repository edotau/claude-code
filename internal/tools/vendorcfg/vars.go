package vendorcfg

import (
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Placeholder patterns across vendors: ${env:VAR}, {env:VAR}, ${VAR:-default}, ${VAR}, $VAR.
var (
	reEnvColonBrace = regexp.MustCompile(`\$\{env:([A-Za-z_][A-Za-z0-9_]*)\}`)
	reCurlyEnvColon = regexp.MustCompile(`\{env:([A-Za-z_][A-Za-z0-9_]*)\}`)
	reBraceDefault  = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*):-([^}]*)\}`)
	reBareDollar    = regexp.MustCompile(`\$([A-Za-z_][A-Za-z0-9_]*)`)
	reNeutralVar    = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
)

// NormalizePlaceholders rewrites vendor-specific env-var placeholders into neutral ${VAR} form.
// Any ${VAR:-default} defaults are returned in defaults keyed by variable name.
func NormalizePlaceholders(s string) (string, map[string]string) {
	if s == "" || !strings.ContainsAny(s, "${") {
		return s, nil
	}
	var defaults map[string]string
	out := reEnvColonBrace.ReplaceAllString(s, `${$1}`)
	out = reCurlyEnvColon.ReplaceAllString(out, `${$1}`)
	out = reBraceDefault.ReplaceAllStringFunc(out, func(match string) string {
		parts := reBraceDefault.FindStringSubmatch(match)
		if len(parts) == 3 {
			if defaults == nil {
				defaults = map[string]string{}
			}
			defaults[parts[1]] = parts[2]
			return "${" + parts[1] + "}"
		}
		return match
	})
	out = reBareDollar.ReplaceAllString(out, `${$1}`)
	return out, defaults
}

// FormatPlaceholders converts neutral ${VAR} references into a vendor's placeholder spelling.
// Supported forms: "${%s}", "${env:%s}", "{env:%s}".
func FormatPlaceholders(s, form string) string {
	if s == "" || form == "" || form == "${%s}" {
		return s
	}
	return reNeutralVar.ReplaceAllStringFunc(s, func(match string) string {
		name := match[2 : len(match)-1]
		return strings.ReplaceAll(form, "%s", name)
	})
}

// ExtractVarNames returns sorted unique variable names referenced as ${VAR} across the inputs.
func ExtractVarNames(values ...string) []string {
	seen := map[string]struct{}{}
	for _, v := range values {
		for _, m := range reNeutralVar.FindAllStringSubmatch(v, -1) {
			seen[m[1]] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(seen))
}

// IsPassthroughEnv reports whether key=val merely forwards an OS env var (X="${X}", X="$X", X="${env:X}").
func IsPassthroughEnv(key, val string) bool {
	norm, _ := NormalizePlaceholders(strings.TrimSpace(val))
	return norm == "${"+key+"}"
}

// NormalizeStringMap normalizes placeholder syntax in all values of m.
func NormalizeStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k], _ = NormalizePlaceholders(v)
	}
	return out
}

// FormatStringMap rewrites neutral ${VAR} placeholders in all values of m using form.
func FormatStringMap(m map[string]string, form string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = FormatPlaceholders(v, form)
	}
	return out
}

// FormatStringSlice rewrites neutral ${VAR} placeholders in all elements of xs using form.
func FormatStringSlice(xs []string, form string) []string {
	if len(xs) == 0 {
		return nil
	}
	out := make([]string, len(xs))
	for i, s := range xs {
		out[i] = FormatPlaceholders(s, form)
	}
	return out
}

// NormalizeStringSlice normalizes placeholder syntax in all elements of xs.
func NormalizeStringSlice(xs []string) []string {
	if len(xs) == 0 {
		return nil
	}
	out := make([]string, len(xs))
	for i, s := range xs {
		out[i], _ = NormalizePlaceholders(s)
	}
	return out
}

// BearerEnvVar extracts VAR when an Authorization header is exactly "Bearer ${VAR}".
func BearerEnvVar(val string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(val), "Bearer ")
	if !ok {
		return ""
	}
	return singleVarName(rest)
}

// singleVarName returns VAR when s is exactly "${VAR}", else "".
func singleVarName(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "${") || !strings.HasSuffix(s, "}") {
		return ""
	}
	name := s[2 : len(s)-1]
	if !reNeutralVar.MatchString("${"+name+"}") || strings.Contains(name, "}") {
		return ""
	}
	return name
}
