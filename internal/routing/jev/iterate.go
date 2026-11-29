package jev

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	iterateScript   = "iterate.sh"
	defaultStudent  = "jev"
	defaultTeachers = "argon,astra"
)

// IterateOpts are `gateway jev --iterate`'s inputs; Extra goes to iterate.sh unchanged.
type IterateOpts struct {
	Model    string // jev, an Open-Jev checkpoint directory, or a Hugging Face or Magnitude model id
	Teachers string // comma-separated jev-teacher names or model ids
	Rounds   int
	Extra    []string
}

// Iterate starts the trainer directory's iterate.sh detached: harvest, fresh gold, judge votes, train, per round.
func (j Job) Iterate(ctx context.Context, o IterateOpts, w io.Writer) error {
	script := filepath.Join(j.Trainer, iterateScript)
	if _, err := os.Stat(script); err != nil {
		return usage("%s not found; --trainer names the directory holding it", script)
	}
	model, err := studentCheckpoint(filepath.Dir(j.Out), cmp.Or(o.Model, defaultStudent))
	if err != nil {
		return err
	}
	teachers, err := j.teacherNames(ctx, cmp.Or(o.Teachers, defaultTeachers))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(j.dir(), 0o755); err != nil {
		return err
	}
	lf, err := openLog(j.file("iterate.log"))
	if err != nil {
		return err
	}
	defer lf.Close()
	args := append([]string{"--model", model, "--teachers", teachers, "--rounds", strconv.Itoa(o.Rounds)}, o.Extra...)
	pid := proc.SpawnDetachedPID(script, args, j.Trainer, lf)
	if pid == 0 {
		return errors.New("could not start " + script)
	}
	fmt.Fprintf(w, "iterate started (pid %d): student %s, teachers %s, %d rounds\nlog: %s\n",
		pid, model, teachers, o.Rounds, j.file("iterate.log"))
	return nil
}

// teacherNames resolves names or model ids to jev-teacher's vote names, so a bad one fails here, not in the log.
func (j Job) teacherNames(ctx context.Context, raw string) (string, error) {
	bin := filepath.Join(j.Trainer, "jev-teacher", "jev-teacher")
	out, err := exec.CommandContext(ctx, bin, "-teachers", raw, "-print-teachers").Output()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return "", usage("teachers %q: %s", raw, strings.TrimSpace(string(ee.Stderr)))
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", bin, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// studentCheckpoint maps jev, a checkpoint directory or a base-model id to the value iterate.sh's --model takes.
func studentCheckpoint(models, model string) (string, error) {
	if model == defaultStudent {
		return model, nil
	}
	if st, err := os.Stat(model); err == nil && st.IsDir() {
		abs, err := filepath.Abs(model)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(filepath.Join(abs, "model.json")); err != nil {
			return "", usage("%s holds no Open-Jev checkpoint (model.json)", model)
		}
		return abs, nil
	}
	if dir := checkpointFor(models, model); dir != "" {
		return dir, nil
	}
	return "", usage("no Open-Jev checkpoint under %s is built on %s; package one, then pass its directory",
		models, model)
}

// checkpointFor is the newest checkpoint under models built on model's base, gold-gate passes before raw ones.
func checkpointFor(models, model string) string {
	want := baseModel(model)
	best, newest := "", time.Time{}
	for _, pattern := range []string{"checkpoint-*", "checkpoint"} {
		found, _ := filepath.Glob(filepath.Join(models, "*", pattern, "model.json"))
		for _, path := range found {
			var meta struct {
				ModelID string `json:"model_id"`
			}
			b, err := os.ReadFile(path)
			st, serr := os.Stat(path)
			if err != nil || serr != nil || json.Unmarshal(b, &meta) != nil || baseModel(meta.ModelID) != want {
				continue
			}
			if st.ModTime().After(newest) {
				best, newest = filepath.Dir(path), st.ModTime()
			}
		}
		if best != "" {
			return best
		}
	}
	return ""
}

// baseModel folds a Hugging Face id (Qwen/Qwen3.5-2B) and a Magnitude id (qwen3.5-2b:gguf:q8) to one key.
func baseModel(id string) string {
	id, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(id)), ":")
	return id[strings.LastIndex(id, "/")+1:]
}
