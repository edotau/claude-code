package httpx_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/edotau/claude-code/internal/platform/httpx"
)

func BenchmarkIsLoopbackHost(b *testing.B) {
	for _, host := range []string{"localhost", "127.0.0.1", "example.test", "[::1]:8080", "127.0.0.1:8080"} {
		b.Run(host, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				httpx.IsLoopbackHost(host)
			}
		})
	}
}

func BenchmarkProxySelection(b *testing.B) {
	client := httpx.NewClient(httpx.Options{ProxyURL: "http://proxy.test:8080", NoProxy: ".internal.test,10.0.0.0/8"})
	defer client.CloseIdleConnections()
	proxy := client.Transport.(*http.Transport).Proxy
	for _, target := range []string{"http://127.0.0.1/api", "https://service.internal.test/api", "https://example.test/api"} {
		b.Run(target, func(b *testing.B) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := proxy(req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
