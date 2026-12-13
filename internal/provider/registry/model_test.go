package registry

import (
	"encoding/json"
	"io/fs"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/google/jsonschema-go/jsonschema"
)

// defaultsFixture is a shipped table: one provider without profiles, one with two, one the overlay repeats.
const defaultsFixture = `{"schema":1,"providers":[
  {"id":"anthropic","name":"Anthropic","wire":"anthropic","surface":"direct",
   "base_url":"https://devhost/anthropic","auth":"key","billing":"api","models":["fixture-sonnet"]},
  {"id":"databricks","name":"Databricks","wire":"openai","surface":"serving",
   "base_url":"https://{host}/serving-endpoints","auth":"m2m","billing":"api",
   "profiles":{"alpha":{"workspace_host":"alpha.devhost"},"beta":{"workspace_host":"beta.devhost"}}},
  {"id":"openai","name":"OpenAI","wire":"responses","surface":"direct",
   "base_url":"https://devhost/openai","auth":"key","billing":"api"}
]}`

// overlayFixture is a vault overlay keyed by provider: one changed row, one redundant row, one added row.
const overlayFixture = `{"providers":{
  "databricks":{"name":"Databricks (owner)","wire":"openai","surface":"serving",
   "base_url":"https://{host}/ai-gateway","auth":"m2m","billing":"api",
   "profiles":{"beta":{"disabled":true},"gamma":{"workspace_host":"gamma.devhost","auth":"pat"}}},
  "openai":{"name":"OpenAI","wire":"responses","surface":"direct",
   "base_url":"https://devhost/openai","auth":"key","billing":"api"},
  "magnitude":{"name":"Magnitude","wire":"openai","auth":"none","billing":"free","disabled":true}
}}`

func loadFixture(t *testing.T, overlay string) *Registry {
	t.Helper()
	reg, err := Load([]byte(defaultsFixture), []byte(overlay))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return reg
}

func profileIDs(profiles []ProfileSpec) []route.ProfileID {
	ids := make([]route.ProfileID, 0, len(profiles))
	for _, profile := range profiles {
		ids = append(ids, profile.ID)
	}
	return ids
}

func TestOverlayRowReplacesDefaultByID(t *testing.T) {
	reg := loadFixture(t, overlayFixture)
	var ids []route.ProviderID
	for _, spec := range reg.AllProviders() {
		ids = append(ids, spec.ID)
	}
	if want := []route.ProviderID{"anthropic", "databricks", "magnitude", "openai"}; !slices.Equal(ids, want) {
		t.Fatalf("providers = %v, want %v", ids, want)
	}
	dbx, ok := reg.Provider(route.ProviderDatabricks)
	if !ok || dbx.Name != "Databricks (owner)" || dbx.BaseURL != "https://{host}/ai-gateway" {
		t.Fatalf("databricks row = %+v, want the overlay row", dbx)
	}
	if got, want := profileIDs(reg.AllProfiles(route.ProviderDatabricks)), []route.ProfileID{"alpha", "beta", "gamma"}; !slices.Equal(got, want) {
		t.Fatalf("all profiles = %v, want %v (default kept, overlay added)", got, want)
	}
	if got, want := profileIDs(reg.DatabricksProfiles()), []route.ProfileID{"alpha", "gamma"}; !slices.Equal(got, want) {
		t.Fatalf("enabled profiles = %v, want %v (disabled beta excluded)", got, want)
	}
	if added, ok := reg.Provider(route.ProviderMagnitude); !ok || !added.Disabled {
		t.Fatalf("overlay-only row = %+v, %v; want it present and disabled", added, ok)
	}
}

func TestOverlayDriftAndIssues(t *testing.T) {
	reg := loadFixture(t, overlayFixture)
	if issues := reg.Issues(); len(issues) != 0 {
		t.Fatalf("issues = %v, want none", issues)
	}
	want := []Drift{
		{Provider: "databricks", Kind: DriftChanged, Fields: []string{"name", "base_url", "profiles.beta", "profiles.gamma"}},
		{Provider: "magnitude", Kind: DriftAdded},
		{Provider: "openai", Kind: DriftRedundant},
	}
	if drift := reg.Drift(); !reflect.DeepEqual(drift, want) {
		t.Fatalf("drift = %+v, want %+v", drift, want)
	}
}

func TestProfileLookup(t *testing.T) {
	reg := loadFixture(t, overlayFixture)
	tests := []struct {
		name     string
		provider route.ProviderID
		profile  route.ProfileID
		found    bool
		login    route.LoginID
		baseURL  string
		auth     reach.AuthKind
		disabled bool
	}{
		{"default profile inherits the overlay row", "databricks", "alpha", true,
			"databricks·alpha", "https://{host}/ai-gateway", reach.AuthM2M, false},
		{"overlay profile keeps its own auth", "databricks", "gamma", true,
			"databricks·gamma", "https://{host}/ai-gateway", reach.AuthPAT, false},
		{"disabled profile still resolves, marked", "databricks", "beta", true,
			"databricks·beta", "https://{host}/ai-gateway", reach.AuthM2M, true},
		{"provider with profiles has no self profile", "databricks", "databricks", false, "", "", "", false},
		{"provider without profiles answers for its own id", "anthropic", "anthropic", true,
			"anthropic·anthropic", "https://devhost/anthropic", reach.AuthKey, false},
		{"unknown profile", "anthropic", "alpha", false, "", "", "", false},
		{"supplied defaults replace the built-in table", "github", "github", false, "", "", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			provider, profile, ok := reg.Profile(tc.provider, tc.profile)
			if ok != tc.found {
				t.Fatalf("found = %v, want %v", ok, tc.found)
			}
			if !ok {
				return
			}
			if provider.ID != tc.provider || profile.Login() != tc.login || profile.BaseURL != tc.baseURL ||
				profile.Auth != tc.auth || profile.Disabled != tc.disabled {
				t.Fatalf("profile = %+v (login %s), want login %s, base %s, auth %s, disabled %v",
					profile, profile.Login(), tc.login, tc.baseURL, tc.auth, tc.disabled)
			}
		})
	}
}

func TestLookupsReturnCopies(t *testing.T) {
	reg := loadFixture(t, overlayFixture)
	spec, _ := reg.Provider(route.ProviderAnthropic)
	spec.Models[0] = "mutated"
	dbx, _ := reg.Provider(route.ProviderDatabricks)
	delete(dbx.Profiles, "alpha")
	if again, _ := reg.Provider(route.ProviderAnthropic); again.Models[0] != "fixture-sonnet" {
		t.Fatalf("models = %v after a caller edit", again.Models)
	}
	if n := len(reg.AllProfiles(route.ProviderDatabricks)); n != 3 {
		t.Fatalf("%d profiles after a caller deleted one from its copy, want 3", n)
	}
}

func TestLoadWithoutOverlay(t *testing.T) {
	reg := loadFixture(t, "")
	if len(reg.Drift()) != 0 {
		t.Fatalf("drift = %+v without an overlay", reg.Drift())
	}
	if got, want := profileIDs(reg.DatabricksProfiles()), []route.ProfileID{"alpha", "beta"}; !slices.Equal(got, want) {
		t.Fatalf("enabled profiles = %v, want %v", got, want)
	}
	builtin, err := Load(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := builtin.Provider(route.ProviderGitHub); !ok {
		t.Fatal("empty defaults did not fall back to the built-in table")
	}
}

func TestDisabledProviderHasNoEnabledProfiles(t *testing.T) {
	reg := loadFixture(t, `{"providers":[{"id":"databricks","disabled":true}]}`)
	if got := reg.DatabricksProfiles(); len(got) != 0 {
		t.Fatalf("enabled profiles = %v on a disabled provider", profileIDs(got))
	}
	if n := len(reg.AllProfiles(route.ProviderDatabricks)); n != 2 {
		t.Fatalf("%d profile rows, want the 2 default rows kept for display", n)
	}
}

func TestOverlayBoundary(t *testing.T) {
	tests := []struct {
		name    string
		overlay string
		wantErr string
	}{
		{"not JSON", `providers: []`, "decode overlay"},
		{"newer schema", `{"schema":2,"providers":[]}`, "schema 2"},
		{"row without id", `{"providers":[{"name":"nameless"}]}`, "without an id"},
		{"duplicate row", `{"providers":[{"id":"openai"},{"id":"openai"}]}`, "twice"},
		{"key disagrees with row id", `{"providers":{"openai":{"id":"google"}}}`, `holds a row with id "google"`},
		{"providers is a scalar", `{"providers":"openai"}`, "want a list of rows"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reg, err := Load([]byte(defaultsFixture), []byte(tc.overlay))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || reg != nil {
				t.Fatalf("Load = %v, %v; want no registry and an error containing %q", reg, err, tc.wantErr)
			}
		})
	}
	// An unknown provider is reported, never refused: new platforms load unchanged.
	reg := loadFixture(t, `{"providers":[{"id":"acme","wire":"openai"}]}`)
	if _, ok := reg.Provider("acme"); !ok {
		t.Fatal("unknown provider row was dropped")
	}
	if issues := reg.Issues(); len(issues) != 1 || !strings.Contains(issues[0], "acme") {
		t.Fatalf("issues = %v, want one naming acme", issues)
	}
}

func TestDefaultsValidateAgainstSchemas(t *testing.T) {
	pairs := []struct {
		name   string
		schema string
		data   []byte
	}{
		{"providers", "providers/providers.schema.json", assets.ProviderDefaults()},
		{"models", "models/models.schema.json", assets.ModelDefaults()},
		{"routing", "routing/routing.schema.json", assets.RoutingDefaults()},
	}
	for _, tc := range pairs {
		rawSchema, err := fs.ReadFile(assets.FS(), tc.schema)
		if err != nil {
			t.Fatalf("%s: read schema %q: %v", tc.name, tc.schema, err)
		}
		var s jsonschema.Schema
		if err := json.Unmarshal(rawSchema, &s); err != nil {
			t.Fatalf("%s: unmarshal schema: %v", tc.name, err)
		}
		resolved, err := s.Resolve(nil)
		if err != nil {
			t.Fatalf("%s: resolve schema: %v", tc.name, err)
		}
		var val any
		if err := json.Unmarshal(tc.data, &val); err != nil {
			t.Fatalf("%s: unmarshal defaults: %v", tc.name, err)
		}
		if err := resolved.Validate(val); err != nil {
			t.Fatalf("%s: defaults violate %s: %v", tc.name, tc.schema, err)
		}
	}
}

func TestShippedDefaultsGoogleOpenAIProfiles(t *testing.T) {
	reg, err := Load(assets.ProviderDefaults(), nil)
	if err != nil {
		t.Fatalf("Load shipped defaults: %v", err)
	}
	if issues := reg.Issues(); len(issues) != 0 {
		t.Fatalf("shipped defaults have issues: %v", issues)
	}
	for _, want := range []struct {
		prov route.ProviderID
		prof route.ProfileID
		auth reach.AuthKind
	}{
		{route.ProviderGoogle, "agy", reach.AuthCLI},
		{route.ProviderGoogle, "gemini-api", reach.AuthKey},
		{route.ProviderOpenAI, "chatgpt", reach.AuthCLI},
		{route.ProviderOpenAI, "openai-api", reach.AuthKey},
	} {
		spec, prof, ok := reg.Profile(want.prov, want.prof)
		if !ok {
			t.Fatalf("missing profile %s/%s", want.prov, want.prof)
		}
		if got := spec.EffectiveAuth(prof).Kind; got != string(want.auth) {
			t.Fatalf("%s/%s effective auth = %q, want %q", want.prov, want.prof, got, want.auth)
		}
	}
}

func TestEffectiveEndpointPreservesHostTemplateForBareProfileBaseURL(t *testing.T) {
	spec := ProviderSpec{
		ID: route.ProviderDatabricks,
		Endpoint: route.EndpointSpec{
			BaseURL:   "https://{host}/serving-endpoints",
			WirePaths: map[route.Wire]string{route.WireAnthropic: "/anthropic"},
		},
	}
	prof := syncProfileFields(ProfileSpec{
		ID: "qa", Provider: route.ProviderDatabricks,
		BaseURL: "https://dbc-test.example.com", WorkspaceHost: "https://dbc-test.example.com",
	})
	eff := spec.EffectiveEndpoint(prof)
	if eff.BaseURL != "https://{host}/serving-endpoints" || eff.Host != "https://dbc-test.example.com" {
		t.Fatalf("EffectiveEndpoint = %+v, want {host} template preserved", eff)
	}
	r := route.Resolved{
		Provider: route.ProviderDatabricks, Profile: "qa",
		Login: route.ProviderDatabricks.Login("qa"), Wire: route.WireAnthropic,
		EndpointSpec: &eff,
	}
	got, err := Endpoint(r, spec, prof)
	want := "https://dbc-test.example.com/serving-endpoints/anthropic"
	if err != nil || got != want {
		t.Fatalf("Endpoint(stamped) = (%q, %v), want %q", got, err, want)
	}
}

func TestMirrorAIGatewayProfilesSharesAuth(t *testing.T) {
	overlay := `{"schema":1,"providers":{"databricks":{"id":"databricks","profiles":{
		"dev":{"id":"dev","provider":"databricks","endpoint":{"host":"https://dbc-dev.example"},"auth":{"m2m":{"client_id":"cid-dev","source_section":"sp-dev"}}},
		"off":{"id":"off","provider":"databricks","endpoint":{"host":"https://dbc-off.example"},"auth":{"kind":"oauth"},"disabled":true}
	}}}}`
	reg, err := Load(nil, []byte(overlay))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if issues := reg.Issues(); len(issues) != 0 {
		t.Fatalf("Issues = %v, want none", issues)
	}
	if got := reg.AIGatewayProfiles(); len(got) != 0 {
		t.Fatalf("AIGatewayProfiles = %v, want no synthetic gw-* mirrors", profileIDs(got))
	}
	principals := reg.DatabricksPrincipals()
	if len(principals) != 2 || principals[0].Auth != reach.AuthM2M || principals[1].Auth != reach.AuthOAuth {
		t.Fatalf("DatabricksPrincipals = %+v, want [m2m, oauth]", principals)
	}
	if principals[0].AuthSpec.ClientSecretRef != SecretName(route.ProviderDatabricks, "dev", "M2M") ||
		principals[0].Options["client_id"] != "cid-dev" || principals[0].Options["cli_profile"] != "sp-dev" {
		t.Fatalf("m2m principal = %+v, want client_id/cli_profile and M2M secret ref", principals[0])
	}
	if principals[1].AuthSpec.SecretRef != SecretName(route.ProviderDatabricks, "dev", "OAUTH") {
		t.Fatalf("oauth principal SecretRef = %q, want databricks OAuth secret", principals[1].AuthSpec.SecretRef)
	}
	spec, dev, ok := reg.Profile(route.ProviderDatabricks, "dev")
	if !ok {
		t.Fatal("missing dev profile")
	}
	r := route.Resolved{
		Provider: route.ProviderDatabricks, Profile: "dev",
		Login: route.ProviderDatabricks.Login("dev"), Surface: route.SurfaceGateway, Wire: route.WireGemini,
	}
	if ep, err := Endpoint(r, spec, dev); err != nil || ep != "https://dbc-dev.example/ai-gateway/gemini/v1beta" {
		t.Fatalf("Endpoint(dev, gateway, gemini) = (%q, %v)", ep, err)
	}
}
