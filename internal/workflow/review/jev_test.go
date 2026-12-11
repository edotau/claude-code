package review

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/jev"
)

func TestVerifyFindingsFailOpen(t *testing.T) {
	findings := []subagents.Finding{
		{ID: "f1", Severity: status.SeverityHigh, File: "a.go", Line: 10, Claim: "nil deref"},
		{ID: "f2", Severity: status.SeverityMedium, File: "b.go", Line: 20, Claim: "leak"},
	}
	if got := VerifyFindings(context.Background(), nil, nil, nil); len(got) != 0 {
		t.Fatalf("empty findings got %d, want 0", len(got))
	}
	gotNil := VerifyFindings(context.Background(), nil, map[string]string{"a.go": "code"}, findings)
	if len(gotNil) != 2 || gotNil[0].LowConfidence || gotNil[1].LowConfidence {
		t.Fatalf("nil client must fail open unflagged: %+v", gotNil)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusInternalServerError)
	}))
	defer srv.Close()
	client, err := jev.NewClient(srv.URL+"/v1/systemone", time.Second)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	gotErr := VerifyFindings(context.Background(), client, nil, findings)
	if len(gotErr) != 2 || gotErr[0].LowConfidence || gotErr[1].LowConfidence || gotErr[0].Risk != 0 {
		t.Fatalf("server error must fail open unflagged: %+v", gotErr)
	}
}

func TestVerifyFindingsFlagsUnsupportedAndGuarded(t *testing.T) {
	srv := newVerifyTestServer(t)
	defer srv.Close()
	client, err := jev.NewClient(srv.URL+"/v1/systemone", time.Second)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	findings := []subagents.Finding{
		{ID: "valid", Severity: status.SeverityHigh, File: "a.go", Line: 12, Claim: "unchecked nil pointer"},
		{ID: "unsup", Severity: status.SeverityMedium, File: "a.go", Line: 30, Claim: "claims index out of bounds"},
		{ID: "guard", Severity: status.SeverityLow, File: "b.go", Line: 5, Claim: "guarded early return"},
	}
	snippets := map[string]string{
		"a.go": "func f(p *int) int { return *p }",
		"b.go": "if x == nil { return 0 }",
	}
	got := VerifyFindings(context.Background(), client, snippets, findings)
	if len(got) != 3 {
		t.Fatalf("got %d findings, want 3", len(got))
	}
	if got[0].LowConfidence || got[0].Finding.ID != "valid" || got[0].Risk > 0.1 {
		t.Fatalf("expected valid bug unflagged, got %+v", got[0])
	}
	if !got[1].LowConfidence || got[1].Finding.ID != "unsup" || got[1].Risk < 0.7 {
		t.Fatalf("expected unsupported claim flagged, got %+v", got[1])
	}
	if !got[2].LowConfidence || got[2].Finding.ID != "guard" || got[2].Risk < 0.79 {
		t.Fatalf("expected guarded claim flagged, got %+v", got[2])
	}
}

func newVerifyTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			State struct {
				Diff    map[string]string `json:"diff"`
				Code    map[string]string `json:"code"`
				Finding struct {
					Claim string `json:"claim"`
				} `json:"finding"`
			} `json:"state"`
			Questions map[string]jev.Question `json:"questions"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(req.Questions) != 3 || req.State.Diff["hunk"] == "" || req.State.Code["context"] == "" {
			http.Error(w, "missing request fields", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jev.Response{Model: "jev-test", Answers: verifyTestAnswers(req.State.Finding.Claim)})
	}))
}

func verifyTestAnswers(claim string) map[string]jev.Answer {
	switch claim {
	case "unchecked nil pointer":
		return map[string]jev.Answer{
			"code_matches_claim": {Type: "noul", Noul: 0.92},
			"correctness_bug":    {Type: "noul", Noul: 0.90},
			"already_guarded":    {Type: "noul", Noul: 0.08},
		}
	case "claims index out of bounds":
		return map[string]jev.Answer{
			"code_matches_claim": {Type: "noul", Noul: 0.25},
			"correctness_bug":    {Type: "noul", Noul: 0.70},
			"already_guarded":    {Type: "noul", Noul: 0.10},
		}
	default:
		return map[string]jev.Answer{
			"code_matches_claim": {Type: "noul", Noul: 0.85},
			"correctness_bug":    {Type: "noul", Noul: 0.60},
			"already_guarded":    {Type: "noul", Noul: 0.80},
		}
	}
}

func TestDedupeSemantic(t *testing.T) {
	srv := newDedupeTestServer(t)
	defer srv.Close()
	client, err := jev.NewClient(srv.URL+"/v1/systemone", time.Second)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	findings := []subagents.Finding{
		// Distinct lines (>3 apart) and <3 shared words so lexical Triage keeps both for semantic dedupe.
		{ID: "a-low-dup", Severity: status.SeverityLow, File: "a.go", Line: 40, Claim: "response stream leaks fd"},
		{ID: "a-crit", Severity: status.SeverityCritical, File: "a.go", Line: 10, Claim: "unclosed HTTP body on error"},
		{ID: "a-med-diff", Severity: status.SeverityMedium, File: "a.go", Line: 90, Claim: "off by one pagination"},
		{ID: "fail-1", Severity: status.SeverityHigh, File: "fail.go", Line: 1, Claim: "missing lock"},
		{ID: "fail-2", Severity: status.SeverityLow, File: "fail.go", Line: 50, Claim: "mutex not held"},
	}
	got := DedupeSemantic(context.Background(), client, findings)
	// Triage order: a-crit (CRITICAL), fail-1 (HIGH), a-med-diff (MEDIUM), a-low-dup (dropped), fail-2 (LOW).
	wantIDs := []string{"a-crit", "fail-1", "a-med-diff", "fail-2"}
	if len(got) != len(wantIDs) {
		t.Fatalf("got %d findings %+v, want %v", len(got), got, wantIDs)
	}
	for i, want := range wantIDs {
		if string(got[i].ID) != want {
			t.Fatalf("index %d = %s, want %s", i, got[i].ID, want)
		}
	}
	if gotNil := DedupeSemantic(context.Background(), nil, findings); len(gotNil) != 5 {
		t.Fatalf("nil client got %d findings, want 5", len(gotNil))
	}
}

func newDedupeTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			State struct {
				File string `json:"file"`
			} `json:"state"`
			Questions map[string]struct {
				Instructions struct {
					Pair struct {
						A subagents.Finding `json:"a"`
						B subagents.Finding `json:"b"`
					} `json:"pair"`
				} `json:"instructions"`
			} `json:"questions"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.State.File == "fail.go" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		answers := map[string]jev.Answer{}
		for key, q := range req.Questions {
			if !strings.HasPrefix(key, "same_issue_") {
				http.Error(w, "unexpected dedupe question key: "+key, http.StatusBadRequest)
				return
			}
			if q.Instructions.Pair.A.ID == "" || q.Instructions.Pair.B.ID == "" {
				http.Error(w, "missing pair in instructions", http.StatusBadRequest)
				return
			}
			p := 0.15
			if q.Instructions.Pair.A.ID == "a-crit" && q.Instructions.Pair.B.ID == "a-low-dup" {
				p = 0.88
			}
			answers[key] = jev.Answer{Type: "noul", Noul: p}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jev.Response{Model: "jev-test", Answers: answers})
	}))
}

func TestReviewVerifyContractDefinesBugMin(t *testing.T) {
	contract, err := loadReviewVerify()
	if err != nil {
		t.Fatalf("loadReviewVerify: %v", err)
	}
	v, ok := contract.Thresholds["bug_min"]
	if !ok || v != 0.3 {
		t.Fatalf("review_verify.thresholds.bug_min = (%v, %v), want (0.3, true)", v, ok)
	}
}

func TestTriageAndVerifyInRepoReadsHeadCommitAndIgnoresDirtyTree(t *testing.T) {
	repo, v1SHA := seedVerifyGitRepo(t)
	var sawV1Distinct atomic.Bool
	srv := newHeadVerifyTestServer(t, &sawV1Distinct)
	defer srv.Close()

	client, err := jev.NewClient(srv.URL+"/v1/systemone", time.Second)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	findings := []subagents.Finding{
		{ID: "f-unsup", Severity: status.SeverityHigh, File: "sample.go", Line: 20, Claim: "unsupported nil deref"},
		{ID: "f-style", Severity: status.SeverityMedium, File: "sample.go", Line: 20, Claim: "rename helper variable"},
		{ID: "f-untracked", Severity: status.SeverityLow, File: "untracked.go", Line: 1, Claim: "dirty only"},
		{ID: "f-escape", Severity: status.SeverityLow, File: "../outside.go", Line: 1, Claim: "traversal probe"},
	}
	got := TriageAndVerifyInRepo(context.Background(), client, repo, v1SHA, findings, "", 0)
	if len(got) != 4 {
		t.Fatalf("must never drop findings (R40), got %d", len(got))
	}
	if !sawV1Distinct.Load() {
		t.Fatalf("expected committed v1 --head blob with wider code.context than diff.hunk")
	}
	byID := map[string]subagents.Finding{}
	for _, f := range got {
		byID[string(f.ID)] = f
	}
	if !strings.Contains(byID["f-unsup"].Reason, "low factual confidence") || !strings.Contains(byID["f-unsup"].Reason, "bug=0.85") {
		t.Fatalf("expected low-confidence advisory with bug score, got %q", byID["f-unsup"].Reason)
	}
	if !strings.Contains(byID["f-style"].Reason, "style/refactor preference") {
		t.Fatalf("expected style advisory on low correctness_bug, got %q", byID["f-style"].Reason)
	}
	if byID["f-untracked"].Reason != "" || byID["f-escape"].Reason != "" {
		t.Fatalf("untracked/escape findings must fail open unannotated, got untracked=%q escape=%q",
			byID["f-untracked"].Reason, byID["f-escape"].Reason)
	}
}

func seedVerifyGitRepo(t *testing.T) (repo, v1SHA string) {
	t.Helper()
	repo = t.TempDir()
	runGit := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	writeSample := func(tag string) {
		var sb strings.Builder
		for i := 1; i <= 40; i++ {
			fmt.Fprintf(&sb, "var line%02d = %q\n", i, tag)
		}
		if err := os.WriteFile(filepath.Join(repo, "sample.go"), []byte(sb.String()), 0o600); err != nil {
			t.Fatalf("write sample.go: %v", err)
		}
	}
	runGit("init")
	writeSample("from_v1")
	runGit("add", "sample.go")
	runGit("commit", "-m", "v1")
	v1SHA = runGit("rev-parse", "HEAD")
	writeSample("from_v2")
	runGit("commit", "-am", "v2")
	writeSample("from_dirty_tree")
	if err := os.WriteFile(filepath.Join(repo, "untracked.go"), []byte("package p\n"), 0o600); err != nil {
		t.Fatalf("write untracked.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(repo), "outside.go"), []byte("secret\n"), 0o600); err != nil {
		t.Fatalf("write outside.go: %v", err)
	}
	return repo, v1SHA
}

func newHeadVerifyTestServer(t *testing.T, sawV1Distinct *atomic.Bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			State     map[string]any          `json:"state"`
			Questions map[string]jev.Question `json:"questions"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if _, isVerify := req.Questions["code_matches_claim"]; !isVerify {
			answers := map[string]jev.Answer{}
			for k := range req.Questions {
				if !strings.HasPrefix(k, "same_issue_") {
					http.Error(w, "bad key "+k, http.StatusBadRequest)
					return
				}
				answers[k] = jev.Answer{Type: "noul", Noul: 0.1}
			}
			_ = json.NewEncoder(w).Encode(jev.Response{Model: "jev-test", Answers: answers})
			return
		}
		finding := req.State["finding"].(map[string]any)
		if _, hasSev := finding["severity"]; hasSev {
			http.Error(w, "finding must not leak severity", http.StatusBadRequest)
			return
		}
		hunk := req.State["diff"].(map[string]any)["hunk"].(string)
		ctxText := req.State["code"].(map[string]any)["context"].(string)
		if strings.Contains(hunk, "from_v2") || strings.Contains(hunk, "from_dirty_tree") ||
			strings.Contains(ctxText, "from_v2") || strings.Contains(ctxText, "from_dirty_tree") {
			http.Error(w, "leaked HEAD or dirty working tree instead of --head", http.StatusBadRequest)
			return
		}
		if len(ctxText) > len(hunk) && strings.Contains(hunk, `20: var line20 = "from_v1"`) {
			sawV1Distinct.Store(true)
		}
		_ = json.NewEncoder(w).Encode(jev.Response{
			Model:   "jev-test",
			Answers: headVerifyAnswers(finding["claim"].(string)),
		})
	}))
}

func headVerifyAnswers(claim string) map[string]jev.Answer {
	if claim == "unsupported nil deref" {
		return map[string]jev.Answer{
			"code_matches_claim": {Type: "noul", Noul: 0.20},
			"correctness_bug":    {Type: "noul", Noul: 0.85},
			"already_guarded":    {Type: "noul", Noul: 0.10},
		}
	}
	return map[string]jev.Answer{
		"code_matches_claim": {Type: "noul", Noul: 0.90},
		"correctness_bug":    {Type: "noul", Noul: 0.12},
		"already_guarded":    {Type: "noul", Noul: 0.05},
	}
}
