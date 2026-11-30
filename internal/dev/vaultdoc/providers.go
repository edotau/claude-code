package vaultdoc

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// ProviderEntry is one provider in the JSON listing: its shape and where its credential resolves from, never the value.
type ProviderEntry struct {
	Name        string            `json:"name"`
	Protocol    string            `json:"protocol"`
	Dialects    []string          `json:"dialects"`
	Auth        string            `json:"auth"`
	Login       string            `json:"login,omitempty"`
	Credential  bool              `json:"credential"`
	Models      map[string]string `json:"models,omitempty"`
	Group       string            `json:"group"` // the family the summary files it under (anthropic, openai, ... local)
	Source      string            `json:"source"`
	Note        string            `json:"note"`
	Host        string            `json:"host,omitempty"` // non-secret: preset host, else BaseURL's scheme+host
	AccountID   string            `json:"accountId,omitempty"`
	WorkspaceID string            `json:"workspaceId,omitempty"`
	Options     providers.Options `json:"options,omitzero"`
}

// NewProviderEntry builds p's listing entry; p.Name is its registry key.
func NewProviderEntry(p *providers.Provider) ProviderEntry {
	e := ProviderEntry{
		Name: p.Name, Protocol: p.Protocol, Dialects: p.Dialects(), Auth: p.Auth.Method(), Login: p.Auth.Login,
		Credential: providers.CredentialPresent(p), Models: p.Models, Group: p.Provider,
		Host: providers.AuthHost(p), AccountID: p.Auth.AccountID, WorkspaceID: p.Auth.WorkspaceID, Options: p.Options,
	}
	e.Source, e.Note = providers.CredSource(p)
	return e
}

// ProviderList is the whole JSON listing, the shape `vault ls providers --format json` prints.
type ProviderList struct {
	Session  string          `json:"session"`
	Default  string          `json:"default"`
	Fallback []string        `json:"fallback,omitempty"`
	List     []ProviderEntry `json:"list"`
}

// ProviderRows is every provider, or the one named; an unknown name is an error.
func ProviderRows(reg *providers.Registry, name string) (ProviderList, error) {
	if name != "" {
		p, err := reg.Get(name)
		if err != nil {
			return ProviderList{}, err
		}
		return ProviderList{List: []ProviderEntry{NewProviderEntry(p)}}, nil
	}
	names := reg.Names()
	list := ProviderList{Default: reg.Default, Fallback: reg.Fallback, List: make([]ProviderEntry, 0, len(names))}
	for _, n := range names {
		list.List = append(list.List, NewProviderEntry(reg.Providers[n]))
	}
	if sel, err := providers.Select(reg, ""); err == nil && sel.Provider != nil {
		list.Session = sel.Provider.Name
	}
	return list, nil
}

// ProviderJSON is the value `vault ls providers [<name>] --format json` encodes: the list, or the one entry.
func ProviderJSON(reg *providers.Registry, name string) (any, error) {
	rows, err := ProviderRows(reg, name)
	if err != nil {
		return nil, err
	}
	if name != "" {
		return rows.List[0], nil
	}
	return rows, nil
}

// ProviderLines is the text view: the summary of profiles whose credential resolves, or one provider's detail.
func ProviderLines(reg *providers.Registry, name string) ([]string, error) {
	if name != "" {
		p, err := reg.Get(name)
		if err != nil {
			return nil, err
		}
		source, note := providers.CredSource(p)
		return providers.ProfileDetail(p, source, note), nil
	}
	var agents []providers.AgentServer
	for _, v := range agent.Names() {
		agents = append(agents, providers.AgentServer{Name: v, Serves: func(p *providers.Provider) bool { return agent.CanServe(v, p) }})
	}
	ready := func(p *providers.Provider) bool { src, _ := providers.CredSource(p); return src != "missing" }
	return providers.ListTable(reg, ready, agents), nil
}

// OverlayFromList turns a `vault ls providers` document into overlay shape; any other document passes through.
func OverlayFromList(doc []byte) (out []byte, stored []string, err error) {
	var top map[string]json.RawMessage
	if json.Unmarshal(doc, &top) != nil || top["list"] == nil {
		return doc, nil, nil
	}
	var list ProviderList
	if err := json.Unmarshal(doc, &list); err != nil {
		return nil, nil, errors.New("the ls providers document has a malformed list")
	}
	reg, err := providers.Load()
	if err != nil {
		return nil, nil, err
	}
	_, out, err = providers.UpdateOverlayDoc(false, func(top map[string]json.RawMessage, _ *vault.Tx) error {
		return providers.EditProviderRows(top, "", func(rows map[string]map[string]json.RawMessage) error {
			for _, e := range list.List { // rows the list omits are kept: a partial list never deletes stored rows
				if e.Name == "" {
					continue // a nameless list item names no row
				}
				row, err := listRowEdit(e, reg.Providers[e.Name], rows[e.Name])
				if err != nil {
					return err
				}
				if row != nil {
					rows[e.Name] = row
					stored = append(stored, e.Name)
				}
			}
			return nil
		})
	})
	if stored == nil {
		stored = []string{} // a list document with no changed row: non-nil so the caller reports "none"
	}
	return out, stored, err
}

// listRowEdit is the overlay row for entry e, or nil when e matches the loaded row cur; base is the stored row.
func listRowEdit(e ProviderEntry, cur *providers.Provider, base map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	if cur == nil {
		cur = &providers.Provider{}
	}
	fields := changedFields(e, cur)
	if len(fields) == 0 {
		return nil, nil
	}
	row := maps.Clone(base)
	if row == nil {
		var err error
		if row, err = providers.BuiltinEntry(e.Name); err != nil {
			return nil, err
		}
	}
	if len(row) == 0 && e.Group != "" {
		fields["provider"] = e.Group
	}
	if m, ok := fields["models"].(map[string]string); ok {
		fields["models"] = mergeModels(row["models"], cur.Models, m)
	}
	for k, v := range fields {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		row[k] = b
	}
	return row, nil
}

// changedFields lists the stored fields of e that differ from cur; the listing shows wire ids, so compare as shown.
func changedFields(e ProviderEntry, cur *providers.Provider) map[string]any {
	fields := map[string]any{}
	if e.Protocol != cur.Protocol {
		fields["protocol"] = e.Protocol
	}
	if e.Group != "" && e.Group != cur.Provider {
		fields["provider"] = e.Group // the listing's group is the row's provider family
	}
	if !reflect.DeepEqual(e.Options, cur.Options) {
		fields["options"] = e.Options
	}
	if !maps.Equal(e.Models, cur.Models) {
		fields["models"] = e.Models
	}
	return fields
}

// mergeModels applies the aliases the list changed or dropped, relative to cur, onto the stored raw models.
func mergeModels(raw json.RawMessage, cur, want map[string]string) map[string]string {
	out := map[string]string{}
	if _ = json.Unmarshal(raw, &out); out == nil {
		out = map[string]string{} // a stored null models value unmarshals to a nil map
	}
	for a := range cur {
		if _, ok := want[a]; !ok {
			delete(out, a)
		}
	}
	for a, id := range want {
		if was, ok := cur[a]; !ok || was != id {
			out[a] = id
		}
	}
	return out
}
