package statefile_test

import (
	"encoding/json"
	"errors"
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
