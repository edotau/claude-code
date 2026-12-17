package gateway

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/inventory"
)

func TestFullDiscoveryKeepsOlderListedVersions(t *testing.T) {
	in := reach.MatrixInput{Schema: reach.MatrixSchema,
		Profiles: []reach.ProfileRef{{Provider: route.ProviderDatabricks, Profile: "dev", Host: "https://dev.example", Auth: reach.AuthM2M}},
		Models:   []route.ModelID{"claude-opus-4-1", "claude-opus-4-5", "claude-opus-4-6", "claude-opus-5"}}
	var rows []reach.Check
	opt, put := discoverCallbacks(discoverOpts{mode: discoverFull, all: true}, in, discoverServing, nil,
		map[string]*callCounts{}, &rows)
	if err := inventory.Discover(context.Background(), in, scopeCaller{}, opt, put); err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(in.Models) {
		t.Fatalf("full discovery verified %d/%d listed versions", len(rows), len(in.Models))
	}
}

type scopeCaller struct{}

func (scopeCaller) Call(_ context.Context, cell reach.Cell) (inventory.CallResult, error) {
	return inventory.CallResult{Served: "databricks-" + cell.Model, Wire: route.WireAnthropic,
		Endpoint: cell.Host + "/serving-endpoints/anthropic/v1/messages", HTTPStatus: 200}, nil
}

func TestScopeDiscoveryRequiresExactListedModel(t *testing.T) {
	for _, group := range []string{discoverServing, discoverGateway} {
		prefix := route.ModelID("")
		if group == discoverGateway {
			prefix = gatewayServedPrefix
		}
		in := reach.MatrixInput{Models: []route.ModelID{prefix + "claude-opus-4-1", prefix + "claude-opus-5"}}
		if err := scopeDiscoverModel(&in, group, "opus"); err == nil {
			t.Fatal("an alias was accepted as an exact discovery pin")
		}
		if err := scopeDiscoverModel(&in, group, "claude-opus-4-1"); err != nil || len(in.Models) != 1 {
			t.Fatalf("older exact model: %v, %v", in.Models, err)
		}
	}
}

func TestDiscoveryScopeValidation(t *testing.T) {
	for _, a := range []discoverArgs{{timeout: -time.Second}, {timeout: time.Second, auth: "api"},
		{timeout: time.Second, model: "databricks:model"}} {
		if validateDiscoverScope(a) == nil {
			t.Fatalf("invalid scope accepted: %+v", a)
		}
	}
	if err := validateDiscoverScope(discoverArgs{timeout: time.Second, auth: "m2m", model: "gpt-5-1"}); err != nil {
		t.Fatal(err)
	}
}

func TestProbeRejectsFalseInferenceEvidence(t *testing.T) {
	for _, body := range []string{`{}`, `{"data":[{"id":"model"}]}`, `{"status":"failed","output":[]}`,
		`{"status":"completed","output":[]}`, `{"status":"completed"`, strings.Repeat(" ", probeBodyLimit+1)} {
		if ok, _ := decodesOnWire(route.WireResponses, []byte(body), nil); ok {
			t.Fatalf("invalid response accepted: %.100s", body)
		}
	}
	good := []byte(`{"id":"resp-test","model":"gpt-5-1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}`)
	if ok, err := decodesOnWire(route.WireResponses, good, nil); !ok {
		t.Fatalf("valid inference rejected: %s", err)
	}
	if ok, err := decodesOnWire(route.WireResponses, good, errors.New("private transport details")); ok || strings.Contains(err, "private") {
		t.Fatalf("read failure was accepted or leaked: %v, %s", ok, err)
	}
}

func TestScopedRowsPreservePrincipalAndModel(t *testing.T) {
	first := testReachCheck("dev", reach.GroupServing, "claude-opus-4-1", "databricks-claude-opus-4-1")
	otherAuth, otherModel := first, first
	otherAuth.Cell.Auth = reach.AuthOAuth
	otherModel.Cell.Model = "claude-opus-5"
	in := reach.MatrixInput{Profiles: []reach.ProfileRef{{Provider: route.ProviderDatabricks, Profile: "dev", Auth: reach.AuthM2M}},
		Models: []route.ModelID{"claude-opus-4-1"}}
	got := filterDiscoverRows([]reach.Check{first, otherAuth, otherModel}, in, discoverServing)
	if len(got) != 1 || got[0].Cell.Auth != reach.AuthM2M || got[0].Cell.Model != "claude-opus-4-1" {
		t.Fatalf("scoped results = %+v", got)
	}
}

func TestProbeUsesSamePrincipalOnBothSurfaces(t *testing.T) {
	reg, _, _ := seedUnifiedWorkspaceInventory(t)
	for _, kind := range []reach.AuthKind{"", reach.AuthM2M, reach.AuthOAuth} {
		p := prober{reg: reg, wire: route.WireAnthropic, auth: kind}
		gw, gwTarget := p.gatewaySide(context.Background(), route.ProviderDatabricks, "dev", "claude-sonnet-5-5")
		srv, srvTarget := p.servingSide("dev", "claude-sonnet-5-5", route.WireAnthropic)
		want := kind
		if want == "" {
			want = reach.AuthM2M
		}
		if gwTarget == nil || srvTarget == nil || gw.Cell.Auth != want || srv.Cell.Auth != want ||
			gwTarget.PrincipalAuth() != string(want) || srvTarget.PrincipalAuth() != string(want) {
			t.Fatalf("%q principal mismatch: gateway=%+v serving=%+v", kind, gw, srv)
		}
	}
}
