package databricks_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/registry"
)

func TestValidateAPIPathAndWorkspaceHost(t *testing.T) {
	if err := databricks.ValidateAPIPath("/api/2.0/serving-endpoints"); err != nil {
		t.Fatalf("ValidateAPIPath(valid) = %v, want nil", err)
	}
	for _, bad := range []string{"", "/other", "https://ws.example.com/api/2.0/clusters", "api/2.0/clusters"} {
		if err := databricks.ValidateAPIPath(bad); err == nil {
			t.Fatalf("ValidateAPIPath(%q) = nil, want error", bad)
		}
	}
	if got := databricks.NormalizeWorkspaceHost(" ws.example.com/api/2.0?x=1 "); got != "https://ws.example.com" {
		t.Fatalf("NormalizeWorkspaceHost(bare) = %q, want https://ws.example.com", got)
	}
	if got := databricks.NormalizeWorkspaceHost("http://localhost:8080/path"); got != "http://localhost:8080" {
		t.Fatalf("NormalizeWorkspaceHost(http) = %q, want http://localhost:8080", got)
	}
	if got := databricks.NormalizeWorkspaceHost("https://"); got != "" {
		t.Fatalf("NormalizeWorkspaceHost(empty host) = %q, want empty", got)
	}
	host := databricks.WorkspaceHost(registry.ProfileSpec{}, auth.DBXSection{Host: "fallback.example.com/path"})
	if host != "https://fallback.example.com" {
		t.Fatalf("WorkspaceHost(fallback) = %q, want https://fallback.example.com", host)
	}
}
