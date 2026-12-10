package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/statefile"
	"github.com/edotau/claude-code/internal/verb"
)

func runReviewReducers(_ context.Context, args []string, streams verb.IO) int {
	var featuresCSV, format string
	var maxLines, maxBytes int
	fs := flag.NewFlagSet("review reducers", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&featuresCSV, "features", "", "comma-separated features (review_overlap,subagent_dedup,output_compact)")
	fs.IntVar(&maxLines, "max-lines", 0, "optional line cap for output_compact (default 80)")
	fs.IntVar(&maxBytes, "max-bytes", 0, "optional byte cap for output_compact (default 6144)")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	usage := verb.SubUsage(fs, "[on|off|status]")
	pos, code := verb.ParseFlags(fs, args, streams, usage)
	if code != -1 {
		return code
	}
	action, err := parseReducersAction(pos, format)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code review reducers: %v\n", err)
		verb.PaintUsage(streams.Err, usage)
		return verb.ExitUsage
	}
	stateDir := paths.StateDir()
	if action == "on" || action == "off" {
		if err := applyReducersToggle(stateDir, action == "on", featuresCSV, maxLines, maxBytes); err != nil {
			return verb.FailRuntime(streams, "review reducers", err)
		}
	}
	return renderReducersStatus(stateDir, format, streams)
}

func parseReducersAction(pos []string, format string) (string, error) {
	if format != "text" && format != "json" {
		return "", fmt.Errorf("unknown format %q", format)
	}
	if len(pos) == 0 {
		return "status", nil
	}
	if len(pos) > 1 {
		return "", fmt.Errorf("expected at most one action (on|off|status), got %d", len(pos))
	}
	action := strings.ToLower(strings.TrimSpace(pos[0]))
	if action != "on" && action != "off" && action != "status" {
		return "", fmt.Errorf("unknown action %q (want on, off, or status)", pos[0])
	}
	return action, nil
}

func applyReducersToggle(stateDir string, enable bool, featuresCSV string, maxLines, maxBytes int) error {
	cfg := statefile.ReadReducers(stateDir)
	cfg.Enabled = enable
	if strings.TrimSpace(featuresCSV) != "" {
		cfg.Features = splitReducerCSV(featuresCSV)
	} else if enable && len(cfg.Features) == 0 {
		cfg.Features = slices.Clone(statefile.AllReducerFeatures)
	}
	if maxLines > 0 {
		cfg.CompactMaxLines = maxLines
	}
	if maxBytes > 0 {
		cfg.CompactMaxBytes = maxBytes
	}
	return statefile.WriteReducers(stateDir, cfg)
}

func splitReducerCSV(csv string) []string {
	var out []string
	for part := range strings.SplitSeq(csv, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func renderReducersStatus(stateDir, format string, streams verb.IO) int {
	cfg := statefile.ReadReducers(stateDir)
	path := statefile.ReducersPath(stateDir)
	if format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{
			"enabled":           cfg.Enabled,
			"features":          cfg.Features,
			"compact_max_lines": cfg.CompactMaxLines,
			"compact_max_bytes": cfg.CompactMaxBytes,
			"updated_at":        cfg.UpdatedAt,
			"path":              path,
		})
	}
	feats := strings.Join(cfg.Features, ",")
	if feats == "" {
		feats = strings.Join(statefile.AllReducerFeatures, ",")
	}
	fmt.Fprintf(streams.Out, "reducers: enabled=%t  features=%s  path=%s\n", cfg.Enabled, feats, path)
	return verb.ExitOK
}
