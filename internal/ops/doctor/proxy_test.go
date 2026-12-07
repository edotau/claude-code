package doctor_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/ops/doctor"
)

func TestProxyCheck(t *testing.T) {
	if got := doctor.Proxy("", time.Second).Run(t.Context()); len(got) != 1 || got[0].Status != doctor.StatusSkip {
		t.Fatalf("Proxy(empty) = %+v, want skip", got)
	}
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()
	if got := doctor.Proxy(okSrv.URL, time.Second).Run(t.Context()); len(got) != 1 || got[0].Status != doctor.StatusOK {
		t.Fatalf("Proxy(200) = %+v, want ok", got)
	}
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer errSrv.Close()
	if got := doctor.Proxy(errSrv.URL, time.Second).Run(t.Context()); len(got) != 1 || got[0].Status != doctor.StatusWarn {
		t.Fatalf("Proxy(503) = %+v, want warn", got)
	}
}
