package databricks

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

const (
	runPollDefault = 2 * time.Second
	runEnvKey      = "ml_env"
	// runEnvClient "4" is the serverless environment version that installs spec.dependencies.
	runEnvClient = "4"
)

// RunOpts is one serverless notebook run: Source is the script body, Language PYTHON or SQL (default PYTHON).
type RunOpts struct {
	Profile, Name, Language, WorkspacePath string
	Source                                 []byte
	Dependencies                           []string
	NoWait                                 bool
	PollInterval                           time.Duration
}

// RunResult is the submitted run's identifiers and, after a wait, its terminal state and notebook output.
type RunResult struct {
	Schema         int             `json:"schema"`
	Profile        route.ProfileID `json:"profile"`
	RunID          int64           `json:"run_id"`
	TaskRunID      int64           `json:"task_run_id,omitempty"`
	WorkspacePath  string          `json:"workspace_path"`
	LifeCycleState string          `json:"life_cycle_state"`
	ResultState    string          `json:"result_state,omitempty"`
	RunPageURL     string          `json:"run_page_url,omitempty"`
	Output         string          `json:"output,omitempty"`
	Error          string          `json:"error,omitempty"`
	ErrorTrace     string          `json:"error_trace,omitempty"`
}

type runGetResponse struct {
	RunID      int64  `json:"run_id"`
	RunPageURL string `json:"run_page_url"`
	State      struct {
		LifeCycleState string `json:"life_cycle_state"`
		ResultState    string `json:"result_state"`
		StateMessage   string `json:"state_message"`
	} `json:"state"`
	Tasks []struct {
		RunID int64 `json:"run_id"`
	} `json:"tasks"`
}

type runOutputResponse struct {
	NotebookOutput struct {
		Result string `json:"result"`
	} `json:"notebook_output"`
	Error      string `json:"error"`
	ErrorTrace string `json:"error_trace"`
}

// apiClient binds one profile's credential so the run steps share it.
type apiClient struct {
	reg     *registry.Registry
	acq     *auth.Acquirer
	profile string
}

func (c apiClient) do(ctx context.Context, method, path string, in, out any) error {
	return apiJSON(ctx, c.reg, c.acq, c.profile, method, path, in, out)
}

// SubmitOneShotRun imports Source as a workspace notebook and runs it once on serverless compute.
func SubmitOneShotRun(ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, opts RunOpts) (RunResult, error) {
	lang, err := runLanguage(opts.Language)
	if err != nil {
		return RunResult{}, err
	}
	profileID, err := ResolveProfileID(reg, opts.Profile)
	if err != nil {
		return RunResult{}, err
	}
	c := apiClient{reg: reg, acq: acq, profile: opts.Profile}
	slug := runSlug(opts.Name)
	wsPath := strings.TrimSpace(opts.WorkspacePath)
	overwrite := wsPath != ""
	if wsPath == "" {
		wsPath = c.defaultRunPath(ctx, uniqueRunName(slug))
	}
	if err := c.importNotebook(ctx, wsPath, lang, notebookSource(lang, opts.Source), overwrite); err != nil {
		return RunResult{}, err
	}
	runID, err := c.submitRun(ctx, slug, wsPath, opts.Dependencies)
	if err != nil {
		return RunResult{}, err
	}
	res := RunResult{Schema: 1, Profile: profileID, RunID: runID, WorkspacePath: wsPath, LifeCycleState: "SUBMITTED"}
	if opts.NoWait {
		return res, nil
	}
	return c.waitRun(ctx, res, opts.PollInterval)
}

func runLanguage(raw string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "", "PYTHON", "PY":
		return "PYTHON", nil
	case "SQL":
		return "SQL", nil
	}
	return "", fmt.Errorf("databricks: unsupported run language %q (want python|sql)", raw)
}

// notebookSource prepends the notebook header the workspace import needs to treat the file as a notebook.
func notebookSource(lang string, src []byte) []byte {
	header := "# Databricks notebook source"
	if lang == "SQL" {
		header = "-- Databricks notebook source"
	}
	if bytes.HasPrefix(bytes.TrimLeft(src, " \t\r\n"), []byte(header)) {
		return src
	}
	return append([]byte(header+"\n"), src...)
}

func runSlug(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	if slug := strings.Trim(b.String(), "-"); slug != "" {
		return slug
	}
	return "run"
}

// defaultRunPath is the caller's home folder, else /Shared when SCIM Me is unavailable to the principal.
func (c apiClient) defaultRunPath(ctx context.Context, slug string) string {
	var me struct {
		UserName string `json:"userName"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/2.0/preview/scim/v2/Me", nil, &me); err == nil && me.UserName != "" {
		return path.Join("/Workspace/Users", me.UserName, ".claude-code/runs", slug)
	}
	return path.Join("/Shared/.claude-code/runs", slug)
}

func uniqueRunName(slug string) string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%d-%s", slug, time.Now().UTC().UnixMilli(), hex.EncodeToString(b[:]))
}

func (c apiClient) importNotebook(ctx context.Context, wsPath, lang string, src []byte, overwrite bool) error {
	dir := map[string]string{"path": path.Dir(wsPath)}
	if err := c.do(ctx, http.MethodPost, "/api/2.0/workspace/mkdirs", dir, nil); err != nil {
		return err
	}
	body := map[string]any{
		"path":      wsPath,
		"format":    "SOURCE",
		"language":  lang,
		"content":   base64.StdEncoding.EncodeToString(src),
		"overwrite": overwrite,
	}
	return c.do(ctx, http.MethodPost, "/api/2.0/workspace/import", body, nil)
}

func (c apiClient) submitRun(ctx context.Context, slug, wsPath string, deps []string) (int64, error) {
	if deps == nil {
		deps = []string{}
	}
	body := map[string]any{
		"run_name": "claude-code " + slug,
		"tasks": []map[string]any{{
			"task_key":        "main",
			"notebook_task":   map[string]string{"notebook_path": wsPath},
			"environment_key": runEnvKey,
		}},
		"environments": []map[string]any{{
			"environment_key": runEnvKey,
			"spec":            map[string]any{"client": runEnvClient, "dependencies": deps},
		}},
	}
	var resp struct {
		RunID int64 `json:"run_id"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/2.2/jobs/runs/submit", body, &resp); err != nil {
		return 0, err
	}
	if resp.RunID == 0 {
		return 0, errors.New("databricks: runs/submit returned no run_id")
	}
	return resp.RunID, nil
}

func (c apiClient) waitRun(ctx context.Context, res RunResult, interval time.Duration) (RunResult, error) {
	if interval <= 0 {
		interval = runPollDefault
	}
	run, err := c.pollRun(ctx, res.RunID, interval)
	if err != nil {
		return res, err
	}
	res.LifeCycleState, res.ResultState = run.State.LifeCycleState, run.State.ResultState
	res.RunPageURL = run.RunPageURL
	// get-output answers only for a task run id; a multi-task parent run id is rejected.
	res.TaskRunID = res.RunID
	if len(run.Tasks) > 0 && run.Tasks[0].RunID != 0 {
		res.TaskRunID = run.Tasks[0].RunID
	}
	var out runOutputResponse
	outPath := "/api/2.2/jobs/runs/get-output?run_id=" + strconv.FormatInt(res.TaskRunID, 10)
	outErr := c.do(ctx, http.MethodGet, outPath, nil, &out)
	res.Output, res.Error, res.ErrorTrace = out.NotebookOutput.Result, out.Error, out.ErrorTrace
	if res.ResultState != "SUCCESS" {
		return res, fmt.Errorf("databricks: run %d ended %s/%s: %s", res.RunID,
			res.LifeCycleState, res.ResultState, firstNonEmpty(res.Error, run.State.StateMessage, "no error text"))
	}
	if outErr != nil {
		return res, outErr
	}
	return res, nil
}

func (c apiClient) pollRun(ctx context.Context, runID int64, interval time.Duration) (runGetResponse, error) {
	getPath := "/api/2.2/jobs/runs/get?run_id=" + strconv.FormatInt(runID, 10)
	for {
		var run runGetResponse
		if err := c.do(ctx, http.MethodGet, getPath, nil, &run); err != nil {
			return run, err
		}
		switch run.State.LifeCycleState {
		case "TERMINATED", "SKIPPED", "INTERNAL_ERROR":
			return run, nil
		}
		if err := sleepCtx(ctx, interval); err != nil {
			return run, err
		}
	}
}
