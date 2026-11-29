package server

import (
	"fmt"
	"net/http"

	"strings"
	"time"

	"github.com/edotau/claude-code/internal/routing/catalog"

	"github.com/edotau/claude-code/internal/routing/databricks/serving"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/served"
)

// noteUnserved drops the endpoint a Databricks 400 (deprecated) names, off the request path.
func (r *Router) noteUnserved(p *providers.Provider, resp *http.Response) {
	if p.Preset != providers.PresetDatabricks || resp.StatusCode != http.StatusBadRequest {
		return
	}
	id, reason, ok := serving.UnservedEndpoint(resp.StatusCode, string(peekBody(resp, 4<<10)))
	if !ok {
		return
	}
	reg, err := r.registry()
	if err != nil || reg.Providers[p.Name] == nil {
		return
	}
	row := reg.Providers[p.Name] // the picker scope hashes the registry row, never a routed copy
	key := p.Name + ":" + id
	r.mu.Lock()
	seen := r.deprecated[key]
	r.deprecated[key] = true
	r.mu.Unlock()
	if seen {
		return
	}
	goStateWrite(r, func() {
		added, err := catalog.RecordDropped(row, id, reason, r.now())
		switch {
		case err != nil:
			r.mu.Lock()
			delete(r.deprecated, key) // a failed write is retried on the next such reply
			r.mu.Unlock()
			fmt.Fprintf(r.log, "proxy: record %s %s on %s: %v\n", id, reason, p.Name, err)
		case added:
			fmt.Fprintf(r.log, "proxy: %s answered %s is %s; dropped from the picker and rotation pool\n", p.Name, id, reason)
		}
	})
}

// gatewayRefresh is how often a provider's persisted gateway marks are re-read from the picker record.
const gatewayRefresh = time.Minute

// gatewayScope keys p's marks by name and workspace host, so a same-name row on another host starts empty.
func gatewayScope(p *providers.Provider) string { return p.Name + "|" + providers.PresetHost(p.Host) }

// gatewayMarked is true when model on Databricks row p is served only via the AI Gateway.
func (r *Router) gatewayMarked(p *providers.Provider, model string) bool {
	if p.Preset != providers.PresetDatabricks || model == "" {
		return false
	}
	scope := gatewayScope(p)
	r.mu.Lock()
	stale := r.now().Sub(r.gatewayAt[scope]) >= gatewayRefresh
	if stale {
		r.gatewayAt[scope] = r.now()
	}
	r.mu.Unlock()
	if stale {
		r.loadGateway(p, scope)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.gateway[scope+":"+providers.MenuID(model)]
	return ok
}

// loadGateway makes p's marks the picker record's; a mark learned within two refreshes stays while its write lands.
func (r *Router) loadGateway(p *providers.Provider, scope string) {
	row := r.sameRow(p)
	if row == nil {
		return
	}
	ids := catalog.GatewayIDs(row)
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, learned := range r.gateway {
		id, ours := strings.CutPrefix(key, scope+":")
		if ours && !ids[id] && r.now().Sub(learned) >= 2*gatewayRefresh {
			delete(r.gateway, key)
		}
	}
	for id := range ids {
		if _, ok := r.gateway[scope+":"+id]; !ok {
			r.gateway[scope+":"+id] = time.Time{}
		}
	}
}

// sameRow is p's registry row while it still names p's workspace; a row renamed onto another host is nil.
func (r *Router) sameRow(p *providers.Provider) *providers.Provider {
	reg, err := r.registry()
	if err != nil || reg.Providers[p.Name] == nil || gatewayScope(reg.Providers[p.Name]) != gatewayScope(p) {
		return nil
	}
	return reg.Providers[p.Name]
}

// markGateway remembers model as gateway-only: logged once, persisted off the request path.
func (r *Router) markGateway(p *providers.Provider, model, id string) {
	key := gatewayScope(p) + ":" + providers.MenuID(model)
	r.mu.Lock()
	_, seen := r.gateway[key]
	r.gateway[key] = r.now()
	r.mu.Unlock()
	if seen {
		return
	}
	fmt.Fprintf(r.log, "proxy: %s answered %s gateway-only; refused and hidden from menus\n", p.Name, id)
	row := r.sameRow(p) // the picker scope hashes the registry row, never a routed copy
	if row == nil {
		return
	}
	goStateWrite(r, func() {
		if err := catalog.RecordGateway(row, id, r.now()); err != nil {
			fmt.Fprintf(r.log, "proxy: record gateway %s on %s: %v\n", id, p.Name, err)
		}
	})
}

// gatewayOnly403 is a Databricks 403 saying the model is served only via Unity AI Gateway; the body stays readable.
func gatewayOnly403(resp *http.Response, p *providers.Provider) bool {
	if p.Preset != providers.PresetDatabricks || resp.StatusCode != http.StatusForbidden {
		return false
	}
	_, ok := serving.GatewayOnly(resp.StatusCode, string(peekBody(resp, 4<<10)))
	return ok
}

// learnGateway marks t's model when resp is a Databricks gateway-only 403; the body stays readable.
func (r *Router) learnGateway(t providers.Target, resp *http.Response) bool {
	if t.Provider.Preset != providers.PresetDatabricks || resp.StatusCode != http.StatusForbidden {
		return false
	}
	id, ok := serving.GatewayOnly(resp.StatusCode, string(peekBody(resp, 4<<10)))
	if ok {
		r.markGateway(t.Provider, t.Model, id)
	}
	return ok
}

// gatewayRefusal is the final answer for a gateway-only model, path or id: no failover, no sibling, no replay.
type gatewayRefusal struct{ msg string }

func (e *gatewayRefusal) Error() string { return e.msg }

// refuseGateway refuses a system.ai id, a gateway path, or a model or endpoint the picker marks gateway-only.
func (r *Router) refuseGateway(p *providers.Provider, model string, paths ...string) error {
	for _, path := range paths {
		if served.IsGatewayPath(path) {
			return &gatewayRefusal{served.GatewayRefusal("the AI Gateway path " + path)}
		}
	}
	if served.IsGatewayModel(model) || r.gatewayMarked(p, model) {
		return &gatewayRefusal{served.GatewayRefusal(model)}
	}
	return nil
}

// viaServing refuses a gateway-only request, else sends; a gateway-only 403 marks the model and is refused.
func (r *Router) viaServing(t providers.Target, url string, send func() (*http.Response, error)) (*http.Response, error) {
	if err := r.refuseGateway(t.Provider, t.Model, url); err != nil {
		return nil, err
	}
	resp, err := send()
	if err == nil && r.learnGateway(t, resp) {
		drain(resp)
		return nil, &gatewayRefusal{served.GatewayRefusal(t.Model)}
	}
	return resp, err
}
