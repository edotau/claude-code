package reach_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
)

func TestReachEnums(t *testing.T) {
	if !reach.AuthOAuth.Valid() || !reach.AuthNone.Valid() || reach.AuthKind("cmd").Valid() {
		t.Fatal("AuthKind.Valid mismatch")
	}
	if !reach.HealthOK.Valid() || !reach.HealthUnknown.Valid() || reach.LoginHealth("").Valid() {
		t.Fatal("LoginHealth.Valid mismatch")
	}
	if !reach.ExposureProxy.Valid() || !reach.ExposureRealCredential.Valid() || reach.Exposure("secret").Valid() {
		t.Fatal("Exposure.Valid mismatch")
	}
}
