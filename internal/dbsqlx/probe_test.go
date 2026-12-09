package dbsqlx

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

func TestProbeLocalEmbedderSkipsDuringActiveTraining(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"qwen3-embed"}]}`)
	}))
	defer srv.Close()

	cfgDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
	t.Setenv("CLAUDE_EMBED_PROVIDER", "")
	t.Setenv("CLAUDE_EMBED_BASE_URL", "")
	t.Setenv("MAGNITUDE_BASE_URL", srv.URL)

	holdPath := proc.TrainingHoldPath(paths.StateDir())
	if _, err := proc.AcquireTrainingHold(holdPath, os.Getpid(), "v11"); err != nil {
		t.Fatalf("AcquireTrainingHold: %v", err)
	}
	if _, _, ok := ProbeLocalEmbedder(context.Background()); ok || hits.Load() != 0 {
		t.Fatalf("ProbeLocalEmbedder(training) = (ok=%v, hits=%d), want (false, 0)", ok, hits.Load())
	}

	if _, err := proc.ReleaseTrainingHold(holdPath, os.Getpid()); err != nil {
		t.Fatalf("ReleaseTrainingHold: %v", err)
	}
	_, cfg, ok := ProbeLocalEmbedder(context.Background())
	if !ok || cfg.Model != "qwen3-embed" || hits.Load() == 0 {
		t.Fatalf("ProbeLocalEmbedder(after release) = (ok=%v, model=%q, hits=%d), want (true, qwen3-embed, >0)",
			ok, cfg.Model, hits.Load())
	}
}
