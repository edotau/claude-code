package databricks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/routing/providers"
)

var secretish = regexp.MustCompile(`(?i)token|secret|password|passwd|pat$|bearer|credential|apikey|key`)

// cfgCandidate must be structurally unable to carry a secret: no secret-named string field, only presence flags.
func TestCandidateHasNoSecretBearingField(t *testing.T) {
	typ := reflect.TypeFor[cfgCandidate]()
	for f := range typ.Fields() {
		if secretish.MatchString(f.Name) && f.Type.Kind() != reflect.Bool {
			t.Errorf("Candidate.%s (%s) looks secret-bearing", f.Name, f.Type)
		}
		switch f.Type.Kind() {
		case reflect.String, reflect.Bool:
		default:
			t.Errorf("Candidate.%s has kind %s; only string/bool fields are allowed", f.Name, f.Type.Kind())
		}
	}
}

func TestSecretValuesNeverAppearInCandidatesOrPlan(t *testing.T) {
	cs, _, err := readCandidates(writeFixtureCfg(t))
	if err != nil {
		t.Fatal(err)
	}
	rows := importPlan(cs, nil, importOptions{})
	var sb strings.Builder
	for _, c := range cs {
		fmt.Fprintf(&sb, "%+v %#v\n", c, c)
		b, _ := json.Marshal(c)
		sb.Write(b)
	}
	for _, r := range rows {
		fmt.Fprintf(&sb, "%+v\n", r)
		if b, err := rowJSON(r, nil); err == nil {
			sb.Write(b)
		}
	}
	for _, leak := range []string{"shh-beta", "qZhbpdbngmpn", "qZjhhcbkjkho", "leak.example"} {
		if strings.Contains(sb.String(), leak) {
			t.Errorf("%q leaked into candidates/plan output", leak)
		}
	}
}

func TestDefaultAndSettingsSectionsAreNeverCandidates(t *testing.T) {
	cs, _, err := readCandidates(writeFixtureCfg(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if strings.EqualFold(c.Name, "default") || c.Name == "__settings__" {
			t.Errorf("section %q became a candidate", c.Name)
		}
	}
	if _, err := readSecrets(writeFixtureCfg(t), "__settings__"); err == nil {
		t.Error("__settings__ is readable as a secret source")
	}
}

func candidatesOf(t *testing.T, cfg string) []cfgCandidate {
	t.Helper()
	p := filepath.Join(t.TempDir(), "cfg")
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	cs, _, err := readCandidates(p)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func candsOf(t *testing.T, body string) map[string]cfgCandidate {
	t.Helper()
	cs := candidatesOf(t, body)
	m := map[string]cfgCandidate{}
	for _, c := range cs {
		m[c.Name] = c
	}
	return m
}

// candCase is one cfg text and what its candidates must hold: count (-1 = any) and named fields of section sec.
type candCase struct {
	name, cfg, sec string
	n              int
	fields         map[string]any // field name -> want; "Skip~" wants a Skip substring
	leak           string         // a value that must not reach any candidate
}

func candCases() []candCase {
	const ex = ".example.cloud.databricks.com"
	unsup := "[azure]\nhost = https://a" + ex + "\nauth_type = azure-cli\n[m2m-nocid]\nhost = https://b" + ex + "\nauth_type = oauth-m2m\n" +
		"[ids]\nhost = https://c" + ex + "\nauth_type = databricks-cli\naccount_id = 1234abcd-0000\nworkspace_id = 42\n"
	explicit := "[p]\nhost = https://p" + ex + "\nauth_type = pat\ntoken = t\nclient_id = c\nclient_secret = s\n" +
		"[u]\nhost = https://u" + ex + "\nauth_type = databricks-cli\ntoken = t\n"
	return []candCase{
		{"headerless keys belong to DEFAULT", "host = https://x.cloud.databricks.com\ntoken = t\n", "DEFAULT", 1,
			map[string]any{"Skip": defaultOnlySkip}, ""},
		{"empty [DEFAULT] yields no skip row", "[DEFAULT]\n", "", 0, nil, ""},
		{"DEFAULT-only file skips without its value", "[DEFAULT]\nhost = https://d" + ex + "\ntoken = qZjooaelliig\n", "DEFAULT", -1,
			map[string]any{"Skip": defaultOnlySkip, "Auth": ""}, "qZjooaelliig"},
		{"unsupported auth_type skipped", unsup, "azure", -1, map[string]any{"Auth": "", "Skip~": "unsupported auth_type"}, ""},
		{"m2m without client_id skipped", unsup, "m2m-nocid", -1, map[string]any{"Auth": "", "Skip": "oauth-m2m profile without client_id"}, ""},
		{"account and workspace ids kept", unsup, "ids", -1,
			map[string]any{"Auth": providers.AuthOAuth, "AccountID": "1234abcd-0000", "WorkspaceID": "42"}, ""},
		{"inline comments stripped", "[a]\nhost = https://a" + ex + " # prod ws\nclient_id = cid # id\nclient_secret = s ; sec\n", "a", -1,
			map[string]any{"Host": "https://a" + ex, "ClientID": "cid", "Auth": providers.AuthM2M}, ""},
		{"quoted values unquoted", "[q]\nhost = \"https://q" + ex + "\"\nclient_id = 'cid-q'\nclient_secret = \"s\"\n", "q", -1,
			map[string]any{"Host": "https://q" + ex, "ClientID": "cid-q", "Skip": ""}, ""},
		{"header with trailing comment", "[x] # work\nhost = https://x" + ex + "\n", "x", -1, map[string]any{"Host": "https://x" + ex}, ""},
		{"duplicate section merges, last wins", "[d]\nhost = https://old" + ex + "\n[e]\nhost = https://e" + ex + "\n[d]\nhost = https://new" + ex +
			"\nclient_id = c\n", "d", -1, map[string]any{"Host": "https://new" + ex, "ClientID": "c"}, ""},
		{"explicit pat wins over inferred m2m", explicit, "p", -1, map[string]any{"Auth": providers.AuthPAT}, ""},
		{"explicit databricks-cli is u2m with no secret", explicit, "u", -1, map[string]any{"Auth": providers.AuthOAuth, "HasSecret": false}, ""},
	}
}

// TestCandidateParsing pins how cfg text becomes candidates: DEFAULT handling, skips, comments, quotes and auth types.
func TestCandidateParsing(t *testing.T) {
	for _, c := range candCases() {
		t.Run(c.name, func(t *testing.T) {
			m := candsOf(t, c.cfg)
			got, ok := m[c.sec]
			if (c.n >= 0 && len(m) != c.n) || (c.sec != "" && !ok) || (c.leak != "" && strings.Contains(fmt.Sprintf("%+v", m), c.leak)) {
				t.Fatalf("candidates = %+v", m)
			}
			for k, want := range c.fields {
				if msg := fieldMismatch(got, k, want); msg != "" {
					t.Errorf("%s (%+v)", msg, got)
				}
			}
		})
	}
}

// fieldMismatch compares one named field of c with want ("Skip~" = Skip contains want); "" when it matches.
func fieldMismatch(c cfgCandidate, k string, want any) string {
	if k == "Skip~" {
		if !strings.Contains(c.Skip, want.(string)) {
			return fmt.Sprintf("Skip = %q, want it to contain %q", c.Skip, want)
		}
		return ""
	}
	if v := reflect.ValueOf(c).FieldByName(k).Interface(); v != want {
		return fmt.Sprintf("%s = %v, want %v", k, v, want)
	}
	return ""
}

func TestParseMultiLineValues(t *testing.T) {
	body := "[m]\ntoken = \"\"\"ab\ncd\"\"\"\nclient_secret = x\\\n  y\nclient_id = `p\nq`\nhost = h # c\n"
	ps, _, _, err := parse(body)
	if err != nil || len(ps) != 1 {
		t.Fatalf("parse = %v, %v", ps, err)
	}
	k := ps[0].keys
	if k["token"] != "ab\ncd" || k["client_secret"] != "xy" || k["client_id"] != "p\nq" || k["host"] != "h" {
		t.Errorf("profile keys = %v", k)
	}
}

func patCand(name string) cfgCandidate {
	return cfgCandidate{Name: name, Host: "https://example.cloud.databricks.com", Auth: providers.AuthPAT, HasSecret: true}
}

func TestPlanSkipsCollidingSecretNames(t *testing.T) {
	rows := importPlan([]cfgCandidate{patCand("a-b"), patCand("a_b")}, nil, importOptions{})
	if rows[0].Action != "add" {
		t.Errorf("first = %+v", rows[0])
	}
	if rows[1].Action != "skip" || rows[1].Reason == "" {
		t.Errorf("second should be skipped with a reason: %+v", rows[1])
	}
}

func TestPlanReplaceOfNoAuthTypeRowSkipsOnlyThatRow(t *testing.T) {
	existing := map[string]json.RawMessage{
		"keep": json.RawMessage(`{"preset":"databricks","host":"https://example.cloud.databricks.com","auth":{"type":"key"}}`),
	}
	rows := importPlan([]cfgCandidate{patCand("keep"), patCand("fresh")}, existing, importOptions{Replace: true})
	if rows[0].Action != "skip" || !strings.Contains(rows[0].Reason, "databricks login --profile keep --auth-type oauth") {
		t.Errorf("existing = %+v", rows[0])
	}
	if rows[1].Action != "add" {
		t.Errorf("fresh = %+v", rows[1])
	}
	top := map[string]json.RawMessage{}
	if err := applyRows(top, rows); err != nil {
		t.Fatal(err)
	}
	if _, ok := existingRows(top)["fresh"]; !ok {
		t.Error("fresh row not applied")
	}
}

// Real cfg bytes: each skipped or merged line is a note by line and section, good profiles keep their host, no values.
func TestCandidatesNotes(t *testing.T) {
	const h = "https://example-ws.cloud.databricks.com"
	for _, tt := range []struct{ name, cfg, profile, note string }{
		{"unterminated header keeps the previous profile",
			"[good]\nhost = " + h + "\n[broken\nhost = https://evil.cloud.databricks.com\ntoken = qZkhkelddlod\n", "good",
			"unable to parse line 3: unterminated section header"},
		{"line without separator", "[g]\nhost = " + h + "\nqZlhjijiglid pasted alone\n", "g",
			`unable to parse line 3 in [g]: no "=" separator`},
		{"repeated key", "[d]\nhost = https://old.cloud.databricks.com\nhost = " + h + "\n", "d",
			`line 3 in [d]: key "host" repeated`},
		{"repeated section", "[d]\nhost = " + h + "\n[e]\nhost = " + h + "\n[d]\ntoken = qZieagdolfga\n", "d",
			"line 5: section [d] repeated"},
		{"DEFAULT beside a profile", "[DEFAULT]\nhost = " + h + "\ntoken = qZcmcleahija\n[p]\nhost = " + h + "\n", "p", "[DEFAULT] skipped"},
		{"multi-line value counts its lines", "[m]\ntoken = \"\"\"qZbfgdpilbki\nmore\"\"\"\nhost = " + h + "\njunk\n", "m",
			"unable to parse line 5 in [m]"},
		{"CRLF, BOM, trailing slash and a value with =", "\ufeff[c]\r\nhost = " + h + "/\r\ntoken = qZgleffijkob==\r\n", "c", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "cfg")
			if err := os.WriteFile(p, []byte(tt.cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			cs, notes, err := readCandidates(p)
			if err != nil || !slices.ContainsFunc(cs, func(c cfgCandidate) bool { return c.Name == tt.profile && c.Host == h }) {
				t.Fatalf("Candidates = %+v, %v; want [%s] with host %s", cs, err, tt.profile, h)
			}
			joined := strings.Join(notes, "\n")
			if (tt.note == "") != (len(notes) == 0) || !strings.Contains(joined, tt.note) {
				t.Errorf("notes = %q, want one containing %q", notes, tt.note)
			}
			if strings.Contains(joined, "FAKE") {
				t.Error("a note carries a value")
			}
		})
	}
}

const benchProfiles = 50

func BenchmarkParse(b *testing.B) {
	var sb strings.Builder
	for i := range benchProfiles {
		fmt.Fprintf(&sb, "[p%d]\nhost = https://w%d.example.com\nauth_type = databricks-cli\n\n", i, i)
	}
	text := sb.String()
	b.ReportAllocs()
	for b.Loop() {
		if _, _, _, err := parse(text); err != nil {
			b.Fatal(err)
		}
	}
}
