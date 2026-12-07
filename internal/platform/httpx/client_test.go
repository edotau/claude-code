package httpx

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const bearerFixture = "Bearer opaque-access-fixture-112233"

// newOrigin serves /redirect?code=&to= and counts every arrival on /final, which needs the credential for a 200.
func newOrigin(t *testing.T, finals *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			code, _ := strconv.Atoi(r.URL.Query().Get("code"))
			w.Header().Set("Location", r.URL.Query().Get("to"))
			w.WriteHeader(code)
			return
		}
		finals.Add(1)
		if r.Header.Get("Authorization") != bearerFixture {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// redirectCase is one Location target; an empty target sends the request straight to /final.
type redirectCase struct {
	name    string
	to      string
	allowed bool
}

func TestCredentialClientRedirects(t *testing.T) {
	var finals atomic.Int32
	home, other := newOrigin(t, &finals), newOrigin(t, &finals)
	homeURL, err := url.Parse(home.URL)
	if err != nil {
		t.Fatal(err)
	}
	clients := map[string]*http.Client{
		"NewClient":               NewClient(Options{Timeout: 2 * time.Second, DialTimeout: time.Second}),
		"WithSameOriginRedirects": WithSameOriginRedirects(&http.Client{Timeout: 2 * time.Second}),
	}
	// Refused targets are never dialed, so documentation addresses stay unreached.
	targets := []redirectCase{
		{"no redirect", "", true},
		{"same origin", home.URL + "/final", true},
		{"relative path", "/final", true},
		{"scheme change", "https://" + homeURL.Host + "/final", false},
		{"host change", "http://192.0.2.10:" + homeURL.Port() + "/final", false},
		{"port change", other.URL + "/final", false},
		{"userinfo added", "http://devhost@" + homeURL.Host + "/final", false},
	}
	for clientName, client := range clients {
		for _, code := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			for _, tc := range targets {
				t.Run(fmt.Sprintf("%s/%d/%s", clientName, code, tc.name), func(t *testing.T) {
					checkRedirect(t, client, home.URL, code, tc, &finals)
				})
			}
		}
	}
}

// checkRedirect posts a credentialed request and asserts it either lands once with the credential or is refused.
func checkRedirect(t *testing.T, client *http.Client, home string, code int, tc redirectCase, finals *atomic.Int32) {
	t.Helper()
	target := home + "/final"
	if tc.to != "" {
		target = fmt.Sprintf("%s/redirect?code=%d&to=%s", home, code, url.QueryEscape(tc.to))
	}
	req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(`{"prompt":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", bearerFixture)
	before := finals.Load()
	resp, err := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	arrived := finals.Load() - before
	if tc.allowed {
		if err != nil || resp.StatusCode != http.StatusOK || arrived != 1 {
			t.Fatalf("err = %v, arrivals = %d; want one 200 carrying the credential", err, arrived)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), "cross-origin HTTP redirect refused") {
		t.Fatalf("err = %v, want cross-origin refusal", err)
	}
	if arrived != 0 {
		t.Fatalf("%d requests followed a refused redirect", arrived)
	}
}

func TestWithSameOriginRedirectsKeepsCallerPolicy(t *testing.T) {
	var finals atomic.Int32
	home := newOrigin(t, &finals)
	asked := 0
	shared := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		asked++
		return errors.New("caller policy stops here")
	}}
	guarded := WithSameOriginRedirects(shared)
	if guarded == shared {
		t.Fatal("the caller's shared client was returned instead of a copy")
	}
	resp, err := guarded.Get(fmt.Sprintf("%s/redirect?code=%d&to=%s", home.URL, http.StatusTemporaryRedirect, url.QueryEscape("/final")))
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "caller policy stops here") || asked != 1 {
		t.Fatalf("err = %v, caller policy asked %d times; want its refusal, once", err, asked)
	}
	if finals.Load() != 0 {
		t.Fatal("redirect was followed past the caller's policy")
	}
	if WithSameOriginRedirects(nil).CheckRedirect == nil {
		t.Fatal("nil client produced a client without a redirect policy")
	}
}

func TestSafeErrorHidesURLs(t *testing.T) {
	secretURL := "https://devhost/token?code=opaque-code-fixture-778899"
	tests := []struct {
		name string
		err  error
		want error
	}{
		{"nil", nil, nil},
		{"canceled", &url.Error{Op: "Post", URL: secretURL, Err: context.Canceled}, context.Canceled},
		{"deadline", &url.Error{Op: "Post", URL: secretURL, Err: context.DeadlineExceeded}, context.DeadlineExceeded},
		{"transport", &url.Error{Op: "Post", URL: secretURL, Err: errors.New("connection reset")}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SafeError(tc.err)
			if tc.err == nil {
				if got != nil {
					t.Fatalf("SafeError(nil) = %v", got)
				}
				return
			}
			if got == nil || strings.Contains(got.Error(), "devhost") || strings.Contains(got.Error(), "opaque-code") {
				t.Fatalf("SafeError = %v, want an error without the URL", got)
			}
			if tc.want != nil && !errors.Is(got, tc.want) {
				t.Fatalf("SafeError = %v, want %v", got, tc.want)
			}
		})
	}
}
