package mcp

import (
	"context"
	"testing"
)

func TestProbeRejectsInvalidConfigs(t *testing.T) {
	res := ProbeStdio(context.Background(), ServerConfig{Name: "remote", Transport: "http", URL: "http://127.0.0.1:1"})
	if res.OK || res.Name != "remote" || res.Error == "" {
		t.Fatalf("ProbeStdio(http) = %+v, want error", res)
	}
	res = Probe(context.Background(), ServerConfig{Name: "broken", Transport: "http"})
	if res.OK || res.Name != "broken" || res.Error == "" {
		t.Fatalf("Probe(missing url) = %+v, want error", res)
	}
}
