package databricks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

const (
	sqlWaitDefault  = 30 * time.Second
	sqlWaitMin      = 5 * time.Second
	sqlWaitMax      = 50 * time.Second
	sqlHTTPHeadroom = 15 * time.Second
	sqlPollInterval = time.Second
	apiErrSnippet   = 400
)

// SQLParam is one named statement parameter, referenced as :name in the statement text.
type SQLParam struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// SQLOpts selects the profile, warehouse (empty = auto) and statement of one ExecSQL call.
type SQLOpts struct {
	Profile, WarehouseID, Statement string
	Params                          []SQLParam
	WaitTimeout                     time.Duration
	RowLimit                        int
}

// SQLResult is the first inline JSON_ARRAY chunk of a finished statement.
type SQLResult struct {
	Schema      int             `json:"schema"`
	Profile     route.ProfileID `json:"profile"`
	WarehouseID string          `json:"warehouse_id"`
	StatementID string          `json:"statement_id"`
	State       string          `json:"state"`
	Columns     []string        `json:"columns"`
	Rows        [][]any         `json:"rows"`
	Truncated   bool            `json:"truncated,omitempty"`
}

type sqlWarehouse struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	State      string `json:"state"`
	Type       string `json:"warehouse_type"`
	Serverless bool   `json:"enable_serverless_compute"`
}

type sqlStatementRequest struct {
	WarehouseID string     `json:"warehouse_id"`
	Statement   string     `json:"statement"`
	WaitTimeout string     `json:"wait_timeout"`
	Disposition string     `json:"disposition"`
	Format      string     `json:"format"`
	RowLimit    int        `json:"row_limit,omitempty"`
	Parameters  []SQLParam `json:"parameters,omitempty"`
}

type sqlStatementResponse struct {
	StatementID string `json:"statement_id"`
	Status      struct {
		State string `json:"state"`
		Error *struct {
			ErrorCode string `json:"error_code"`
			Message   string `json:"message"`
		} `json:"error"`
	} `json:"status"`
	Manifest struct {
		Schema struct {
			Columns []struct {
				Name string `json:"name"`
			} `json:"columns"`
		} `json:"schema"`
		Truncated bool `json:"truncated"`
	} `json:"manifest"`
	Result struct {
		DataArray [][]any `json:"data_array"`
		NextChunk string  `json:"next_chunk_internal_link"`
	} `json:"result"`
}

// ResolveWarehouse returns explicitID, else the best warehouse: running serverless, running PRO, any of those, first.
func ResolveWarehouse(
	ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, profile, explicitID string,
) (string, error) {
	if id := strings.TrimSpace(explicitID); id != "" {
		return id, nil
	}
	var list struct {
		Warehouses []sqlWarehouse `json:"warehouses"`
	}
	if err := apiJSON(ctx, reg, acq, profile, http.MethodGet, "/api/2.0/sql/warehouses", nil, &list); err != nil {
		return "", err
	}
	if id := pickWarehouse(list.Warehouses); id != "" {
		return id, nil
	}
	return "", errors.New("databricks: no SQL warehouse visible to this principal; " +
		"create one or pass --warehouse <id>")
}

func pickWarehouse(whs []sqlWarehouse) string {
	ranks := []func(sqlWarehouse) bool{
		func(w sqlWarehouse) bool { return w.State == "RUNNING" && w.Serverless },
		func(w sqlWarehouse) bool { return w.State == "RUNNING" && w.Type == "PRO" },
		func(w sqlWarehouse) bool { return w.Serverless || w.Type == "PRO" },
		func(sqlWarehouse) bool { return true },
	}
	for _, match := range ranks {
		for _, w := range whs {
			if w.ID != "" && match(w) {
				return w.ID
			}
		}
	}
	return ""
}

// ExecSQL runs one statement through the Statement Execution API and polls until it reaches a terminal state.
func ExecSQL(ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, opts SQLOpts) (SQLResult, error) {
	if strings.TrimSpace(opts.Statement) == "" {
		return SQLResult{}, errors.New("databricks: empty SQL statement")
	}
	profileID, err := ResolveProfileID(reg, opts.Profile)
	if err != nil {
		return SQLResult{}, err
	}
	whID, err := ResolveWarehouse(ctx, reg, acq, opts.Profile, opts.WarehouseID)
	if err != nil {
		return SQLResult{}, err
	}
	wait := clampSQLWait(opts.WaitTimeout)
	req := sqlStatementRequest{
		WarehouseID: whID,
		Statement:   opts.Statement,
		WaitTimeout: fmt.Sprintf("%ds", int(wait.Seconds())),
		Disposition: "INLINE",
		Format:      "JSON_ARRAY",
		RowLimit:    opts.RowLimit,
		Parameters:  opts.Params,
	}
	var resp sqlStatementResponse
	err = apiJSONWithTimeout(ctx, reg, acq, opts.Profile, http.MethodPost, "/api/2.0/sql/statements", req, &resp, wait+sqlHTTPHeadroom)
	if err != nil {
		return SQLResult{}, err
	}
	if resp, err = pollStatement(ctx, reg, acq, opts.Profile, resp); err != nil {
		return SQLResult{}, err
	}
	return sqlResultFrom(profileID, whID, resp), statementError(resp)
}

func clampSQLWait(d time.Duration) time.Duration {
	if d <= 0 {
		return sqlWaitDefault
	}
	return min(max(d, sqlWaitMin), sqlWaitMax)
}

func pollStatement(
	ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, profile string, resp sqlStatementResponse,
) (sqlStatementResponse, error) {
	for resp.Status.State == "PENDING" || resp.Status.State == "RUNNING" {
		if resp.StatementID == "" {
			return resp, errors.New("databricks: statement response carries no statement_id")
		}
		if err := sleepCtx(ctx, sqlPollInterval); err != nil {
			return resp, err
		}
		var next sqlStatementResponse
		path := "/api/2.0/sql/statements/" + resp.StatementID
		if err := apiJSON(ctx, reg, acq, profile, http.MethodGet, path, nil, &next); err != nil {
			return resp, err
		}
		resp = next
	}
	return resp, nil
}

func statementError(resp sqlStatementResponse) error {
	switch resp.Status.State {
	case "SUCCEEDED":
		return nil
	case "FAILED", "CANCELED", "CLOSED":
		msg := ""
		if e := resp.Status.Error; e != nil {
			msg = strings.TrimSpace(e.ErrorCode + ": " + e.Message)
		}
		return fmt.Errorf("databricks: statement %s %s %s", resp.StatementID, resp.Status.State, msg)
	}
	return fmt.Errorf("databricks: statement %s ended in unexpected state %q", resp.StatementID, resp.Status.State)
}

func sqlResultFrom(profile route.ProfileID, whID string, resp sqlStatementResponse) SQLResult {
	cols := make([]string, 0, len(resp.Manifest.Schema.Columns))
	for _, c := range resp.Manifest.Schema.Columns {
		cols = append(cols, c.Name)
	}
	rows := resp.Result.DataArray
	if rows == nil {
		rows = [][]any{}
	}
	return SQLResult{
		Schema:      1,
		Profile:     profile,
		WarehouseID: whID,
		StatementID: resp.StatementID,
		State:       resp.Status.State,
		Columns:     cols,
		Rows:        rows,
		Truncated:   resp.Manifest.Truncated || resp.Result.NextChunk != "",
	}
}

// ResolveProfileID names the workspace profile an empty or explicit profile flag resolves to.
func ResolveProfileID(reg *registry.Registry, profile string) (route.ProfileID, error) {
	_, prof, err := resolveEnvProfile(reg, strings.TrimSpace(profile))
	if err != nil {
		return "", err
	}
	return prof.ID, nil
}

// apiJSON sends in as JSON (nil = no body), fails on HTTP >= 300 with the API message, and decodes into out.
func apiJSON(
	ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, profile, method, path string, in, out any,
) error {
	return apiJSONWithTimeout(ctx, reg, acq, profile, method, path, in, out, 0)
}

func apiJSONWithTimeout(
	ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, profile, method, path string,
	in, out any, timeout time.Duration,
) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return fmt.Errorf("databricks: encode %s body: %w", path, err)
		}
	}
	res, err := APIDo(ctx, reg, acq, profile, method, path, body, timeout)
	if err != nil {
		return err
	}
	if res.Status >= http.StatusMultipleChoices {
		return fmt.Errorf("databricks: %s %s: HTTP %d: %s", method, apiPathOnly(path), res.Status, apiErrorText(res.Body))
	}
	if out == nil || len(res.Body) == 0 {
		return nil
	}
	if err := json.Unmarshal(res.Body, out); err != nil {
		return fmt.Errorf("databricks: decode %s: %w", apiPathOnly(path), err)
	}
	return nil
}

func apiPathOnly(path string) string {
	before, _, _ := strings.Cut(path, "?")
	return before
}

func apiErrorText(body []byte) string {
	var e struct {
		ErrorCode string `json:"error_code"`
		Message   string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && (e.ErrorCode != "" || e.Message != "") {
		return strings.TrimSpace(e.ErrorCode + " " + e.Message)
	}
	text := strings.TrimSpace(string(body))
	if len(text) > apiErrSnippet {
		text = text[:apiErrSnippet] + "..."
	}
	return text
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
