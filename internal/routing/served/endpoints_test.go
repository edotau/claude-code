package served

import "testing"

func TestGatewayPathAndURL(t *testing.T) {
	for _, c := range []struct{ dialect, path string }{
		{ProtocolAnthropic, "/ai-gateway/anthropic/v1/messages"},
		{ProtocolResponses, "/ai-gateway/mlflow/v1/responses"},
		{ProtocolOpenAI, "/ai-gateway/mlflow/v1/chat/completions"},
		{ProtocolGemini, ""},
		{ProtocolInvocations, ""},
		{"", ""},
	} {
		if got := GatewayPath(c.dialect); got != c.path {
			t.Errorf("GatewayPath(%q) = %q, want %q", c.dialect, got, c.path)
		}
		want := ""
		if c.path != "" {
			want = "https://h.example" + c.path
		}
		if got := GatewayURL("https://h.example/", c.dialect); got != want {
			t.Errorf("GatewayURL(%q) = %q, want %q", c.dialect, got, want)
		}
	}
}
