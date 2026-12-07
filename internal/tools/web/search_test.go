package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/edotau/claude-code/internal/core/capability"
)

func TestSearchClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("Authorization = %q, want Bearer test-key", r.Header.Get("Authorization"))
		}
		var payload SearchRequest
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		if payload.Query != "golang" || payload.MaxResults != DefaultMaxResults ||
			payload.Topic != DefaultTopic || payload.Depth != DefaultDepth {
			t.Errorf("unexpected payload defaults: %+v", payload)
		}
		_ = json.NewEncoder(w).Encode(SearchResponse{
			Answer:  "Go language",
			Results: []SearchHit{{Title: "Go", URL: "https://go.dev", Score: 0.9}},
		})
	}))
	defer srv.Close()

	client := &Client{APIKey: " test-key ", Endpoint: srv.URL, HTTP: srv.Client()}
	resp, err := client.Search(context.Background(), SearchRequest{Query: " golang ", IncludeAnswer: true})
	if err != nil || resp.Query != "golang" || resp.Answer != "Go language" || len(resp.Results) != 1 {
		t.Fatalf("Search() = (%+v, %v)", resp, err)
	}
	if _, err := (&Client{Endpoint: srv.URL}).Search(context.Background(), SearchRequest{Query: "q"}); err == nil {
		t.Fatal("Search without APIKey = nil, want error")
	}
	if _, err := client.Search(context.Background(), SearchRequest{Query: "  "}); err == nil {
		t.Fatal("Search with blank query = nil, want error")
	}
	failClient := &Client{APIKey: "test-key", Endpoint: srv.URL + "/fail", HTTP: srv.Client()}
	if _, err := failClient.Search(context.Background(), SearchRequest{Query: "golang"}); err == nil {
		t.Fatal("Search on 401 = nil, want error")
	}
}

func TestSearchToolContract(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(SearchResponse{
			Answer: "Go language", Results: []SearchHit{{Title: "Go", URL: "https://go.dev", Score: 0.9}},
		})
	}))
	defer srv.Close()
	client := &Client{APIKey: "test-key", Endpoint: srv.URL, HTTP: srv.Client()}
	out, err := NewSearchTool(client).Call(context.Background(), map[string]any{"query": "golang", "include_answer": true})
	if err != nil || out["answer"] != "Go language" {
		t.Fatalf("SearchTool.Call = (%v, %v)", out, err)
	}
	var te *capability.ToolError
	failClient := &Client{APIKey: "test-key", Endpoint: srv.URL + "/fail", HTTP: srv.Client()}
	if _, err := NewSearchTool(failClient).Call(context.Background(), map[string]any{"query": "golang"}); !errors.As(err, &te) || te.Code != capability.ErrAuth {
		t.Fatalf("SearchTool 401 err = %v, want ErrAuth", err)
	}
	if _, err := NewSearchTool(nil).Call(context.Background(), map[string]any{"query": "golang"}); !errors.As(err, &te) || te.Code != capability.ErrUnavailable {
		t.Fatalf("SearchTool nil err = %v, want ErrUnavailable", err)
	}
}
