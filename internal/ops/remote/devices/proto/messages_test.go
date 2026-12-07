package proto_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/ops/remote/devices/proto"
)

func TestDeviceIDAndTokenValidation(t *testing.T) {
	id, err := proto.ParseDeviceID("dev-0123abcd")
	if err != nil || id.String() != "dev-0123abcd" {
		t.Fatalf("ParseDeviceID valid = (%q, %v)", id, err)
	}
	for _, bad := range []string{"", "dev-0123ABCD", "dev-123", "dev-0123abcd0", "dev-0123zzzz", "xev-0123abcd"} {
		if _, err := proto.ParseDeviceID(bad); err == nil {
			t.Fatalf("ParseDeviceID(%q) unexpectedly succeeded", bad)
		}
	}

	goodTok := "ccp_" + strings.Repeat("a", 32)
	if !proto.ValidToken(goodTok, "ccp_", 16) {
		t.Fatalf("ValidToken(%q) = false, want true", goodTok)
	}
	for _, bad := range []string{
		"ccd_" + strings.Repeat("a", 32),
		"ccp_" + strings.Repeat("A", 32),
		"ccp_" + strings.Repeat("a", 30),
		"ccp_" + strings.Repeat("g", 32),
	} {
		if proto.ValidToken(bad, "ccp_", 16) {
			t.Fatalf("ValidToken(%q) = true, want false", bad)
		}
	}
}

func TestPairAcceptAndNameValidation(t *testing.T) {
	valid := proto.PairAccept{
		Schema: proto.Schema,
		Token:  "ccp_" + strings.Repeat("f", 32),
		Name:   "Work Phone",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("PairAccept.Validate: %v", err)
	}

	badAccepts := []proto.PairAccept{
		{Schema: 2, Token: valid.Token, Name: valid.Name},
		{Schema: proto.Schema, Token: "ccd_" + strings.Repeat("f", 64), Name: valid.Name},
		{Schema: proto.Schema, Token: valid.Token, Name: ""},
		{Schema: proto.Schema, Token: valid.Token, Name: " padded "},
		{Schema: proto.Schema, Token: valid.Token, Name: strings.Repeat("a", 81)},
		{Schema: proto.Schema, Token: valid.Token, Name: "line\nbreak"},
		{Schema: proto.Schema, Token: valid.Token, Name: string([]byte{0xff})},
	}
	for i, p := range badAccepts {
		if err := p.Validate(); err == nil {
			t.Fatalf("bad PairAccept %d unexpectedly validated: %+v", i, p)
		}
	}
}

func TestMessageJSONRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	ev := proto.SessionEvent{
		Schema: proto.Schema,
		Type:   proto.Snapshot,
		At:     now,
		Sessions: []proto.SessionStatus{
			{ID: "s1", Name: "main", Status: status.DispatchRunning, UpdatedAt: now},
		},
	}
	data, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal SessionEvent: %v", err)
	}
	var got proto.SessionEvent
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal SessionEvent: %v", err)
	}
	if got.Schema != proto.Schema || got.Type != proto.Snapshot || len(got.Sessions) != 1 || got.Sessions[0].Status != status.DispatchRunning {
		t.Fatalf("round-trip SessionEvent = %+v", got)
	}
}
