package browser

import (
	"context"
	"testing"
)

func TestOpenURLRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name        string
		rawURL      string
		browserPath string
	}{
		{"empty url", "", ""},
		{"whitespace url", "   ", ""},
		{"flag url", "-https://example.com", ""},
		{"control char", "https://example.com/a\nb", ""},
		{"inline space", "https://example.com/a b", ""},
		{"non-http scheme", "file:///etc/hosts", ""},
		{"missing host", "https://", ""},
		{"flag browser path", "https://example.com", "-a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := OpenURL(context.Background(), tc.rawURL, tc.browserPath); err == nil {
				t.Fatalf("OpenURL(%q, %q) = nil, want error", tc.rawURL, tc.browserPath)
			}
		})
	}
}
