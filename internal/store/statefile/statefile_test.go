package statefile_test

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/store/statefile"
)

type sampleDoc struct {
	Schema int    `json:"schema"`
	Value  string `json:"value"`
}

func TestRegistryEncodeDecodeAndMigrate(t *testing.T) {
	reg := statefile.NewRegistry()
	if err := reg.Register(statefile.Format{Name: "", Version: 1}); !errors.Is(err, statefile.ErrInvalidSchema) {
		t.Fatalf("empty name = %v, want ErrInvalidSchema", err)
	}
	if err := reg.Register(statefile.Format{Name: "bad", Version: 0}); !errors.Is(err, statefile.ErrInvalidSchema) {
		t.Fatalf("version 0 = %v, want ErrInvalidSchema", err)
	}
	mig := func(from int, raw []byte) ([]byte, error) {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		m["schema"] = from + 1
		m["value"] = m["old"]
		delete(m, "old")
		return json.Marshal(m)
	}
	if err := reg.Register(statefile.Format{Name: "rec", Kind: statefile.KindRecord, Version: 2, Migrate: mig}); err != nil {
		t.Fatalf("Register(rec): %v", err)
	}
	if err := reg.Register(statefile.Format{Name: "rec", Version: 2}); !errors.Is(err, statefile.ErrDuplicateFormat) {
		t.Fatalf("duplicate register = %v, want ErrDuplicateFormat", err)
	}
	if _, ok := reg.Lookup("rec"); !ok || len(reg.All()) != 1 {
		t.Fatalf("Lookup/All mismatch: %v", reg.All())
	}

	var got sampleDoc
	orig, err := reg.Decode("rec", []byte(`{"old":"migrated"}`), &got)
	if err != nil || orig != 1 || got.Schema != 2 || got.Value != "migrated" {
		t.Fatalf("Decode(v1->v2) = (orig=%d, doc=%+v, err=%v)", orig, got, err)
	}
	if _, err := reg.Decode("rec", []byte(`{"schema":3}`), &got); !errors.Is(err, statefile.ErrNewerSchema) {
		t.Fatalf("Decode(newer) = %v, want ErrNewerSchema", err)
	}
	if _, err := reg.Decode("missing", []byte(`{"schema":1}`), &got); !errors.Is(err, statefile.ErrUnknownFormat) {
		t.Fatalf("Decode(unknown) = %v, want ErrUnknownFormat", err)
	}
	if _, err := reg.Encode("rec", sampleDoc{Schema: 1, Value: "x"}); !errors.Is(err, statefile.ErrInvalidSchema) {
		t.Fatalf("Encode(wrong schema) = %v, want ErrInvalidSchema", err)
	}
	encoded, err := reg.Encode("rec", sampleDoc{Schema: 2, Value: "ok"})
	if err != nil || len(encoded) == 0 || encoded[len(encoded)-1] != '\n' {
		t.Fatalf("Encode(v2) = (%q, %v)", encoded, err)
	}
}

func TestJSONAndJSONLFileIO(t *testing.T) {
	reg := statefile.NewRegistry()
	if err := reg.Register(statefile.Format{Name: "doc", Version: 1}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "doc.json")
	want := sampleDoc{Schema: 1, Value: "persisted"}
	if err := statefile.WriteJSON(reg, "doc", jsonPath, want, 0o600); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	got, err := statefile.ReadJSON[sampleDoc](reg, "doc", jsonPath)
	if err != nil || got != want {
		t.Fatalf("ReadJSON = (%+v, %v), want %+v", got, err, want)
	}

	logPath := filepath.Join(dir, "events.jsonl")
	for _, item := range []string{"a", "b"} {
		if err := statefile.AppendJSONL(logPath, sampleDoc{Schema: 1, Value: item}, 0o600); err != nil {
			t.Fatalf("AppendJSONL(%s): %v", item, err)
		}
	}
	var seen []string
	if err := statefile.ScanJSONL(logPath, func(d sampleDoc) error {
		seen = append(seen, d.Value)
		return nil
	}); err != nil || !slices.Equal(seen, []string{"a", "b"}) {
		t.Fatalf("ScanJSONL = (%v, %v), want [a b]", seen, err)
	}
	stop := errors.New("stop early")
	if err := statefile.ScanJSONL(logPath, func(sampleDoc) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("ScanJSONL(stop) = %v, want stop", err)
	}
}

func TestWriterManifest(t *testing.T) {
	m := statefile.NewWriterManifest()
	m.Register("pkg/b", "runs/*.json", "runs/*.json", "", "cache/**/*.json")
	m.Register("pkg/a", "state.json")

	all := m.All()
	if len(all) != 2 || all[0].Package != "pkg/a" || !slices.Equal(all[1].Patterns, []string{"runs/*.json", "cache/**/*.json"}) {
		t.Fatalf("All = %+v", all)
	}
	for _, okPath := range []string{"runs/1.json", "cache/a.json", "cache/x/y/a.json"} {
		if !m.Allowed("pkg/b", okPath) {
			t.Errorf("Allowed(pkg/b, %q) = false, want true", okPath)
		}
	}
	for _, badPath := range []string{"", "/etc/passwd", "../escape", "runs/../../escape", "other/1.json"} {
		if m.Allowed("pkg/b", badPath) {
			t.Errorf("Allowed(pkg/b, %q) = true, want false", badPath)
		}
	}
	if m.Allowed("pkg/unknown", "state.json") {
		t.Fatal("Allowed returned true for unregistered package")
	}
}
