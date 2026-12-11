package route

import (
	"cmp"
	"maps"
	"slices"
	"strings"
)

// EndpointSpec describes one provider or profile HTTP endpoint template and header policy.
type EndpointSpec struct {
	Host        string            `json:"host,omitempty"`
	BaseURL     string            `json:"base_url,omitempty"`
	WirePaths   map[Wire]string   `json:"wire_paths,omitempty"`
	HTTPVersion string            `json:"http_version,omitempty"`
	HeadersAdd  map[string]string `json:"headers_add,omitempty"`
	HeadersDrop []string          `json:"headers_drop,omitempty"`
}

// Clone returns a copy that shares no map or slice with the receiver.
func (e EndpointSpec) Clone() EndpointSpec {
	e.WirePaths = maps.Clone(e.WirePaths)
	e.HeadersAdd = maps.Clone(e.HeadersAdd)
	e.HeadersDrop = slices.Clone(e.HeadersDrop)
	return e
}

// Merge overlays non-empty fields of over onto a copy of e.
func (e EndpointSpec) Merge(over EndpointSpec) EndpointSpec {
	out := e.Clone()
	out.Host = cmp.Or(over.Host, out.Host)
	out.BaseURL = cmp.Or(over.BaseURL, out.BaseURL)
	out.HTTPVersion = cmp.Or(over.HTTPVersion, out.HTTPVersion)
	out.WirePaths = out.mergeWirePaths(out.WirePaths, over.WirePaths)
	out.HeadersAdd = stringMap(out.HeadersAdd).merge(over.HeadersAdd)
	out.HeadersDrop = stringSlice(out.HeadersDrop).addUnique(over.HeadersDrop)
	return out
}

func (EndpointSpec) mergeWirePaths(base, over map[Wire]string) map[Wire]string {
	if len(base) == 0 && len(over) == 0 {
		return nil
	}
	out := maps.Clone(base)
	if out == nil {
		out = make(map[Wire]string, len(over))
	}
	maps.Copy(out, over)
	return out
}

// IsZero reports whether every field of e is empty.
func (e EndpointSpec) IsZero() bool {
	return e.Host == "" && e.BaseURL == "" && len(e.WirePaths) == 0 &&
		e.HTTPVersion == "" && len(e.HeadersAdd) == 0 && len(e.HeadersDrop) == 0
}

// AuthSpec holds non-secret credential acquisition metadata and vault secret references.
type AuthSpec struct {
	Kind            string   `json:"kind,omitempty"`
	Header          string   `json:"header,omitempty"`
	Prefix          string   `json:"prefix,omitempty"`
	SecretRef       string   `json:"secret_ref,omitempty"`
	ClientIDRef     string   `json:"client_id_ref,omitempty"`
	ClientSecretRef string   `json:"client_secret_ref,omitempty"`
	AuthCommand     []string `json:"auth_command,omitempty"`
	AccountCommand  []string `json:"account_command,omitempty"`
}

// Clone returns a copy that shares no slice with the receiver.
func (a AuthSpec) Clone() AuthSpec {
	a.AuthCommand = slices.Clone(a.AuthCommand)
	a.AccountCommand = slices.Clone(a.AccountCommand)
	return a
}

// Merge overlays non-empty fields of over onto a copy of a; changing Kind drops parent credential sources.
func (a AuthSpec) Merge(over AuthSpec) AuthSpec {
	out := a.Clone()
	if over.Kind != "" && out.Kind != "" && over.Kind != out.Kind {
		out.SecretRef, out.ClientIDRef, out.ClientSecretRef = "", "", ""
		out.AuthCommand, out.AccountCommand = nil, nil
	}
	out.Kind = cmp.Or(over.Kind, out.Kind)
	if over.Header != "" && !strings.EqualFold(over.Header, out.Header) {
		out.Header, out.Prefix = over.Header, over.Prefix
	} else {
		out.Header = cmp.Or(over.Header, out.Header)
		out.Prefix = cmp.Or(over.Prefix, out.Prefix)
	}
	out.SecretRef = cmp.Or(over.SecretRef, out.SecretRef)
	out.ClientIDRef = cmp.Or(over.ClientIDRef, out.ClientIDRef)
	out.ClientSecretRef = cmp.Or(over.ClientSecretRef, out.ClientSecretRef)
	if len(over.AuthCommand) > 0 {
		out.AuthCommand = slices.Clone(over.AuthCommand)
	}
	if len(over.AccountCommand) > 0 {
		out.AccountCommand = slices.Clone(over.AccountCommand)
	}
	return out
}

// IsZero reports whether every field of a is empty.
func (a AuthSpec) IsZero() bool {
	return a.Kind == "" && a.Header == "" && a.Prefix == "" &&
		a.SecretRef == "" && a.ClientIDRef == "" && a.ClientSecretRef == "" &&
		len(a.AuthCommand) == 0 && len(a.AccountCommand) == 0
}

// ModelNamingSpec defines how plain catalog model IDs map to upstream served model IDs and wires.
type ModelNamingSpec struct {
	ServedTemplate   string          `json:"served_template,omitempty"`
	VersionSeparator string          `json:"version_separator,omitempty"`
	ModelWires       map[string]Wire `json:"model_wires,omitempty"`
}

// Clone returns a copy that shares no map with the receiver.
func (m ModelNamingSpec) Clone() ModelNamingSpec {
	m.ModelWires = maps.Clone(m.ModelWires)
	return m
}

// Merge overlays non-empty fields of over onto a copy of m.
func (m ModelNamingSpec) Merge(over ModelNamingSpec) ModelNamingSpec {
	out := m.Clone()
	out.ServedTemplate = cmp.Or(over.ServedTemplate, out.ServedTemplate)
	out.VersionSeparator = cmp.Or(over.VersionSeparator, out.VersionSeparator)
	out.ModelWires = out.mergeWires(out.ModelWires, over.ModelWires)
	return out
}

// IsZero reports whether every field of m is empty.
func (m ModelNamingSpec) IsZero() bool {
	return m.ServedTemplate == "" && m.VersionSeparator == "" && len(m.ModelWires) == 0
}

// Prefix returns the literal prefix before "{model}" when ServedTemplate has a single "{model}" suffix, else empty.
func (m ModelNamingSpec) Prefix() string {
	prefix, ok := strings.CutSuffix(m.ServedTemplate, "{model}")
	if !ok || strings.Contains(prefix, "{model}") {
		return ""
	}
	return prefix
}

// FormatServed maps a catalog model ID to its upstream served ID according to m.
func (m ModelNamingSpec) FormatServed(model ModelID) ModelID {
	if model == "" {
		return ""
	}
	s := string(model)
	if m.VersionSeparator == "." {
		s = m.rewriteSep(s, '-', '.')
	}
	if prefix := m.Prefix(); prefix != "" {
		if !strings.HasPrefix(s, prefix) {
			return ModelID(prefix + s)
		}
		return ModelID(s)
	}
	if m.ServedTemplate != "" && strings.Contains(m.ServedTemplate, "{model}") {
		s = strings.ReplaceAll(m.ServedTemplate, "{model}", s)
	}
	return ModelID(s)
}

// ParseCatalog reverses FormatServed to recover the plain catalog model ID.
func (m ModelNamingSpec) ParseCatalog(served ModelID) ModelID {
	if served == "" {
		return ""
	}
	s := string(served)
	if m.VersionSeparator == "." {
		s = m.rewriteSep(s, '.', '-')
	}
	if prefix := m.Prefix(); prefix != "" {
		if rest, ok := strings.CutPrefix(s, prefix); ok && rest != "" {
			s = rest
		}
	}
	return ModelID(s)
}

// RunnersSpec declares an agent binding's default and allowed execution runners.
type RunnersSpec struct {
	Default Runner   `json:"default,omitempty"`
	Allowed []Runner `json:"allowed,omitempty"`
}

// Clone returns a copy that shares no slice with the receiver.
func (r RunnersSpec) Clone() RunnersSpec {
	r.Allowed = slices.Clone(r.Allowed)
	return r
}

// Merge overlays non-empty fields of over onto a copy of r.
func (r RunnersSpec) Merge(over RunnersSpec) RunnersSpec {
	out := r.Clone()
	out.Default = cmp.Or(over.Default, out.Default)
	if len(over.Allowed) > 0 {
		out.Allowed = slices.Clone(over.Allowed)
	}
	return out
}

// AgentBindingSpec declares per-agent routing and child-launch wiring attached to a provider or profile.
type AgentBindingSpec struct {
	Agent     AgentID           `json:"agent,omitempty"`
	Label     string            `json:"label,omitempty"`
	Group     int               `json:"group,omitempty"`
	Pools     []Pool            `json:"pools,omitempty"`
	Runners   RunnersSpec       `json:"runners,omitzero"`
	ViaProxy  *bool             `json:"via_proxy,omitempty"`
	EnvSet    map[string]string `json:"env_set,omitempty"`
	EnvUnset  []string          `json:"env_unset,omitempty"`
	CLIFlags  []string          `json:"cli_flags,omitempty"`
	Abilities []string          `json:"abilities,omitempty"`
}

// Clone returns a copy that shares no map, slice, or pointer with the receiver.
func (b AgentBindingSpec) Clone() AgentBindingSpec {
	b.Pools = slices.Clone(b.Pools)
	b.Runners = b.Runners.Clone()
	if b.ViaProxy != nil {
		v := *b.ViaProxy
		b.ViaProxy = &v
	}
	b.EnvSet = maps.Clone(b.EnvSet)
	b.EnvUnset = slices.Clone(b.EnvUnset)
	b.CLIFlags = slices.Clone(b.CLIFlags)
	b.Abilities = slices.Clone(b.Abilities)
	return b
}

// Merge overlays non-empty fields of over onto a copy of b.
func (b AgentBindingSpec) Merge(over AgentBindingSpec) AgentBindingSpec {
	out := b.Clone()
	out.Agent = cmp.Or(over.Agent, out.Agent)
	out.Label = cmp.Or(over.Label, out.Label)
	if over.Group != 0 {
		out.Group = over.Group
	}
	if len(over.Pools) > 0 {
		out.Pools = slices.Clone(over.Pools)
	}
	out.Runners = out.Runners.Merge(over.Runners)
	if over.ViaProxy != nil {
		v := *over.ViaProxy
		out.ViaProxy = &v
	}
	out.EnvSet = stringMap(out.EnvSet).merge(over.EnvSet)
	out.EnvUnset = stringSlice(out.EnvUnset).addUnique(over.EnvUnset)
	out.CLIFlags = stringSlice(out.CLIFlags).addUnique(over.CLIFlags)
	out.Abilities = stringSlice(out.Abilities).addUnique(over.Abilities)
	return out
}

// IsZero reports whether every field of b is empty.
func (b AgentBindingSpec) IsZero() bool {
	return b.Agent == "" && b.Label == "" && b.Group == 0 && len(b.Pools) == 0 &&
		b.Runners.Default == "" && len(b.Runners.Allowed) == 0 && b.ViaProxy == nil &&
		len(b.EnvSet) == 0 && len(b.EnvUnset) == 0 && len(b.CLIFlags) == 0 && len(b.Abilities) == 0
}

func (ModelNamingSpec) rewriteSep(id string, from, to byte) string {
	changed := false
	for i := 1; i+1 < len(id); i++ {
		if id[i] == from && id[i-1] >= '0' && id[i-1] <= '9' && id[i+1] >= '0' && id[i+1] <= '9' {
			changed = true
			break
		}
	}
	if !changed {
		return id
	}
	var stack [64]byte
	buf := stack[:0]
	if len(id) > len(stack) {
		buf = make([]byte, 0, len(id))
	}
	buf = append(buf, id...)
	for i := 1; i+1 < len(buf); i++ {
		if buf[i] == from && buf[i-1] >= '0' && buf[i-1] <= '9' && buf[i+1] >= '0' && buf[i+1] <= '9' {
			buf[i] = to
		}
	}
	return string(buf)
}

func (ModelNamingSpec) mergeWires(base, over map[string]Wire) map[string]Wire {
	if len(base) == 0 && len(over) == 0 {
		return nil
	}
	out := maps.Clone(base)
	if out == nil {
		out = make(map[string]Wire, len(over))
	}
	maps.Copy(out, over)
	return out
}

type stringMap map[string]string

func (base stringMap) merge(over map[string]string) map[string]string {
	if len(base) == 0 && len(over) == 0 {
		return nil
	}
	out := maps.Clone(map[string]string(base))
	if out == nil {
		out = make(map[string]string, len(over))
	}
	maps.Copy(out, over)
	return out
}

type stringSlice []string

func (base stringSlice) addUnique(extra []string) []string {
	out := slices.Clone([]string(base))
	for _, s := range extra {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
