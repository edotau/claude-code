package served

import "testing"

func TestIsGatewayPathDecodes(t *testing.T) {
	for path, want := range map[string]bool{
		"/ai-gateway/x": true, "/%61i-gateway/x": true, "/%2561i-gateway/x": true, "/serving-endpoints/system%2Eai.m": true,
		"/serving-endpoints/m": false,
	} {
		if got := IsGatewayPath(path); got != want {
			t.Errorf("IsGatewayPath(%q) = %v, want %v", path, got, want)
		}
	}
}
