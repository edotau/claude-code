package reachdb

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

func sampleCheck(profile route.ProfileID, model route.ModelID, status reach.CheckStatus, httpStatus int, errKind string) reach.Check {
	return reach.Check{
		Schema: reach.MatrixSchema,
		Cell: reach.Cell{
			Provider: route.ProviderDatabricks, Profile: profile, Host: "https://dev.example",
			Auth: reach.AuthM2M, Group: reach.GroupServing, Model: model,
		},
		Served: "databricks-" + model, Wire: route.WireAnthropic,
		Endpoint: "https://dev.example/serving-endpoints", Status: status,
		HTTPStatus: httpStatus, ErrorKind: errKind, CheckedAt: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
	}
}

func TestStoreRoundTripAndMode(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "reach.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	info, err := os.Stat(dbPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("reach.db mode = %o (err=%v), want 0600", info.Mode().Perm(), err)
	}
	rows := []reach.Check{
		sampleCheck("user-dev", "claude-sonnet-5-5", reach.CheckOK, 200, ""),
		sampleCheck("user-dev", "claude-haiku-5-5", reach.CheckFail, 429, "http_429"),
		sampleCheck("user-dev", "gpt-5-4-mini", reach.CheckUntested, 0, "non_chat"),
	}
	for _, r := range rows {
		if err := st.Put(ctx, r); err != nil {
			t.Fatalf("Put(%s): %v", r.Cell.ID(), err)
		}
	}
	all, err := st.List(ctx)
	if err != nil || len(all) != 3 {
		t.Fatalf("List() = (%d, %v), want 3 rows", len(all), err)
	}
	ok, err := st.Verified(ctx)
	if err != nil || len(ok) != 1 || ok[0].Cell.Model != "claude-sonnet-5-5" {
		t.Fatalf("Verified() = (%+v, %v), want 1 ok sonnet row", ok, err)
	}
}

func TestPutAllAtomicAndReadOnlyMissing(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.db")
	if _, err := OpenReadOnly(ctx, missing); err == nil {
		t.Fatal("OpenReadOnly(missing) = nil, want error")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("OpenReadOnly created missing file: %v", err)
	}

	dbPath := filepath.Join(dir, "reach.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	valid1 := sampleCheck("user-dev", "claude-sonnet-5-5", reach.CheckOK, 200, "")
	valid2 := sampleCheck("user-qa", "claude-sonnet-5-5", reach.CheckOK, 200, "")
	invalid := sampleCheck("user-prod", "claude-sonnet-5-5", reach.CheckOK, 429, "")
	if err := st.PutAll(ctx, []reach.Check{valid1, valid2, invalid}); err == nil {
		t.Fatal("PutAll(with incomplete row) = nil, want error")
	}
	got, err := st.List(ctx)
	if err != nil || len(got) != 0 {
		t.Fatalf("after rejected PutAll, List() = (%d, %v), want 0 rows", len(got), err)
	}
	if err := st.PutAll(ctx, []reach.Check{valid1, valid2}); err != nil {
		t.Fatalf("PutAll(valid): %v", err)
	}
	ro, err := OpenReadOnly(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly(existing): %v", err)
	}
	defer func() { _ = ro.Close() }()
	if verified, err := ro.Verified(ctx); err != nil || len(verified) != 2 {
		t.Fatalf("ro.Verified() = (%d, %v), want 2", len(verified), err)
	}
}

func TestDualPrincipalCoexistence(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "reach.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	m2mRow := sampleCheck("dev", "claude-sonnet-5-5", reach.CheckOK, 200, "")
	m2mRow.Cell.Auth = reach.AuthM2M
	oauthRow := sampleCheck("dev", "claude-sonnet-5-5", reach.CheckFail, 403, "auth")
	oauthRow.Cell.Auth = reach.AuthOAuth
	if err := st.PutAll(ctx, []reach.Check{m2mRow, oauthRow}); err != nil {
		t.Fatalf("PutAll(m2m+oauth): %v", err)
	}
	all, err := st.List(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("List() = (%d, %v), want 2 coexisting principal rows", len(all), err)
	}
	ok, err := st.Verified(ctx)
	if err != nil || len(ok) != 1 || ok[0].Cell.Auth != reach.AuthM2M {
		t.Fatalf("Verified() = (%+v, %v), want m2m CheckOK preserved alongside oauth CheckFail", ok, err)
	}
}
