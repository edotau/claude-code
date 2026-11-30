package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/served"
)

func TestCanOneShotHTTP(t *testing.T) {
	httpProv := &providers.Provider{Name: "p1", Protocol: providers.ProtocolOpenAI, BaseURL: "https://api.example.com/v1", Auth: providers.Auth{Type: providers.AuthNone}}
	cliProv := &providers.Provider{Name: "p2", Protocol: providers.ProtocolOpenAI, BaseURL: "https://api.example.com/v1", Auth: providers.Auth{Type: providers.AuthCLI}}
	if !CanOneShotHTTP(httpProv, "m1", RunOptions{Prompt: "hi"}) {
		t.Fatal("expected HTTP provider with tools=false to allow one-shot HTTP")
	}
	if !CanOneShotHTTP(httpProv, "m1", RunOptions{Prompt: "hi", OutputSchema: `{"type":"object"}`, Attach: []string{"a.txt"}}) {
		t.Fatal("expected OutputSchema and Attach with tools=false to allow one-shot HTTP")
	}
	if CanOneShotHTTP(cliProv, "m1", RunOptions{Prompt: "hi"}) {
		t.Fatal("CLI-auth provider must not use one-shot HTTP")
	}
	if CanOneShotHTTP(httpProv, "m1", RunOptions{Prompt: "hi", Tools: true}) {
		t.Fatal("tools=true must not use one-shot HTTP")
	}
	binFile := filepath.Join(t.TempDir(), "bad.bin")
	if err := os.WriteFile(binFile, []byte{0x00, 0x01}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OneShotHTTP(context.Background(), providers.Target{Provider: httpProv, Model: "m1"},
		RunOptions{Prompt: "hi", Attach: []string{binFile}}, wire.Discard); !errors.Is(err, ErrBadAttach) {
		t.Fatalf("binary attach err = %v, want ErrBadAttach", err)
	}
}

func TestOneShotHTTPDialects(t *testing.T) {
	txtFile := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(txtFile, []byte("file-body-here"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, protocol, sse, wantAns string
		wantOut                      int
	}{
		{"openai-chat", providers.ProtocolOpenAI, "data: {\"model\":\"m-chat\",\"error\":null,\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: {\"choices\":[{\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n", "ok", 2},
		{"openai-responses", providers.ProtocolResponses, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"m-resp\",\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}}\n\n", "done", 3},
		{"anthropic", providers.ProtocolAnthropic, "data: {\"type\":\"message_start\",\"message\":{\"model\":\"m-anth\",\"usage\":{\"input_tokens\":4,\"output_tokens\":1}}}\n\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"yes\"}}\n\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":6}}\n\ndata: {\"type\":\"message_stop\"}\n\n", "yes", 6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				gotBody = string(raw)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, tc.sse)
			}))
			defer srv.Close()
			p := &providers.Provider{Name: "testp", Protocol: tc.protocol, BaseURL: srv.URL,
				Routes: map[string]string{tc.protocol: srv.URL}, Auth: providers.Auth{Type: providers.AuthNone}}
			var out bytes.Buffer
			res, err := OneShotHTTP(context.Background(), providers.Target{Provider: p, Model: "m1"},
				RunOptions{Prompt: "ping", Effort: "low", Attach: []string{txtFile}, OutputSchema: `{"type":"object"}`}, wire.NewTextSink(&out))
			if err != nil {
				t.Fatalf("OneShotHTTP(%s) err = %v", tc.name, err)
			}
			if res.Answer != tc.wantAns || out.String() != tc.wantAns || res.Usage.OutputTokens != tc.wantOut {
				t.Fatalf("got answer=%q stream=%q out=%d, want %q / %d", res.Answer, out.String(), res.Usage.OutputTokens, tc.wantAns, tc.wantOut)
			}
			if !strings.Contains(gotBody, "file-body-here") || !strings.Contains(gotBody, `\"type\":\"object\"`) {
				t.Fatalf("body(%s) missing attach or schema: %s", tc.name, gotBody)
			}
		})
	}
}

func TestParseOneShotChatEdgeCases(t *testing.T) {
	if _, _, err := parseOneShotStream(providers.ProtocolOpenAI, strings.NewReader(""), io.Discard); err == nil {
		t.Fatal("empty stream must fail")
	}
	const size = 5 << 20
	big := strings.Repeat("b", size)
	stream := ": comment\n" +
		`data: {"model":"m","choices":[{"delta":{"content":"` + big + `"}}]}` + "\n\n" +
		"data: {not json\n" +
		`data: {"choices":[{"delta":{"content":"end"}}],"usage":{"prompt_tokens":2,"completion_tokens":1}}` + "\n" +
		"data: [DONE]\n"
	var out strings.Builder
	usage, model, err := parseOneShotStream(providers.ProtocolOpenAI, strings.NewReader(stream), &out)
	if err != nil || out.String() != big+"end" || model != "m" || usage != (wire.Usage{InputTokens: 2, OutputTokens: 1}) {
		t.Fatalf("err=%v len=%d model=%q usage=%+v", err, out.Len(), model, usage)
	}
}

func TestHTTPRunnerGeminiChatParts(t *testing.T) {
	for _, content := range []string{
		`"hello"`,
		`[{"type":"text","text":"hel"},{"type":"text","text":"lo"}]`,
		`[{"type":"reasoning","text":"private"},{"type":"text","text":"hello"}]`,
	} {
		t.Run(content, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/chat/completions" {
					t.Errorf("path = %q, want existing chat endpoint", r.URL.Path)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"model\":\"gemini-served\",\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n", content)
			}))
			defer srv.Close()
			p := &providers.Provider{Name: "test", Protocol: providers.ProtocolOpenAI, BaseURL: srv.URL,
				Auth: providers.Auth{Type: providers.AuthNone}}
			req := RunOptions{Prompt: "ping", HTTPDirect: true}
			if !CanOneShotHTTP(p, "gemini-requested", req) {
				t.Fatal("this request must already be HTTP-eligible")
			}
			var stream bytes.Buffer
			res, err := OneShotHTTP(t.Context(), providers.Target{Provider: p, Model: "gemini-requested"}, req, wire.NewTextSink(&stream))
			want := wire.Result{Provider: "test", Model: "gemini-served", Reported: "gemini-served", Answer: "hello",
				Usage: wire.Usage{InputTokens: 5, OutputTokens: 2}}
			if err != nil || !reflect.DeepEqual(res, want) || stream.String() != "hello" {
				t.Fatalf("result=%+v stream=%q err=%v, want %+v", res, stream.String(), err, want)
			}
		})
	}
}

func TestOneShotHTTPGatewayRedirectIsFatal(t *testing.T) {
	var gatewayHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/ai-gateway/") {
			gatewayHits.Add(1)
			return
		}
		http.Redirect(w, r, "/ai-gateway/mlflow/v1/chat", http.StatusFound)
	}))
	defer srv.Close()
	p := &providers.Provider{Name: "testp", Protocol: providers.ProtocolOpenAI, BaseURL: srv.URL,
		Auth: providers.Auth{Type: providers.AuthNone}}
	_, err := OneShotHTTP(t.Context(), providers.Target{Provider: p, Model: "m1"}, RunOptions{Prompt: "ping"}, wire.Discard)
	var re *retry.Error
	if !errors.As(err, &re) || re.Kind != retry.KindFatal {
		t.Fatalf("err = %v, want a fatal retry.Error", err)
	}
	if n := gatewayHits.Load(); n != 0 {
		t.Fatalf("gateway destination got %d requests, want 0", n)
	}
}

// The one-shot redirect guard refuses gateway destinations and leaving Databricks serving; other paths follow.
func TestOneShotRedirectRefusesOnlyGateway(t *testing.T) {
	for _, c := range []struct {
		from, to string
		refused  bool
	}{
		{"/serving-endpoints/m/invocations", "/ai-gateway/mlflow/v1/chat", true},
		{"/v1/messages", "/v1/system.ai.m/x", true},
		{"/serving-endpoints/m/invocations", "/login", true},
		{"/v1/chat/completions", "/v2/chat/completions", false},
		{"/serving-endpoints/a", "/serving-endpoints/b", false},
	} {
		first := httptest.NewRequest(http.MethodPost, "https://w.example.com"+c.from, nil)
		next := httptest.NewRequest(http.MethodPost, "https://w.example.com"+c.to, nil)
		if err := oneShotRedirect(next, []*http.Request{first}); (err != nil) != c.refused {
			t.Errorf("%s -> %s: err = %v, want refused=%v", c.from, c.to, err, c.refused)
		}
	}
}

func TestOneShotHTTPGatewayOnlyMark(t *testing.T) {
	vaulttest.Use(t)
	const model = "databricks-gpt-6-2-sol"
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method+" "+r.URL.Path != "POST /serving-endpoints/chat/completions" {
			t.Errorf("upstream request = %s %s, want POST serving chat", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprintf(w, `{"message":"Foundation model endpoint '%s' is a newly launched model available only via Unity Gateway"}`, model)
	}))
	defer srv.Close()
	oldClient := oneShotClient
	oneShotClient = srv.Client()
	t.Cleanup(func() { oneShotClient = oldClient })
	p := &providers.Provider{Name: "gateway-test", Provider: "databricks", Preset: providers.PresetDatabricks,
		Protocol: providers.ProtocolOpenAI, BaseURL: srv.URL + "/serving-endpoints", Auth: providers.Auth{Type: providers.AuthNone}}
	if marks := catalog.GatewayIDs(p); len(marks) != 0 {
		t.Fatalf("fresh provider has gateway marks: %v", marks)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for _, name := range []string{"first 403 is fatal and recorded", "next request refused without upstream"} {
		t.Run(name, func(t *testing.T) {
			_, err := OneShotHTTP(ctx, providers.Target{Provider: p, Model: model}, RunOptions{Prompt: "ping"}, wire.Discard)
			var fatal *retry.Error
			if !errors.As(err, &fatal) || fatal.Kind != retry.KindFatal || !strings.Contains(err.Error(), served.GatewayRefusal(model)) {
				t.Fatalf("OneShotHTTP error = %v, want fatal gateway refusal", err)
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("upstream calls = %d, want exactly one across both requests", n)
			}
			if marks := catalog.GatewayIDs(p); len(marks) != 1 || !marks[providers.MenuID(model)] {
				t.Fatalf("gateway marks = %v, want only %s retained", marks, model)
			}
		})
	}
}
