package served

import "testing"

func TestIsGatewayPathDecodes(t *testing.T) {
	for path, want := range map[string]bool{
		"/ai-gateway/x": true, "/%61i-gateway/x": true, "/%2561i-gateway/x": true, "/serving-endpoints/system%2Eai.m": true,
		"/serving-endpoints/m": false, "/ai-gateway-compatible/v1": false, "https://system.ai.example.com/serving-endpoints/m": false,
		"/serving-endpoints/m?next=/ai-gateway/x": false, "https://w.example.com/ai-gateway/x": true,
	} {
		if got := IsGatewayPath(path); got != want {
			t.Errorf("IsGatewayPath(%q) = %v, want %v", path, got, want)
		}
	}
}
