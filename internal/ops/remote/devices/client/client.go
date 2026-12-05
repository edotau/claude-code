// Package client calls a remote devices host: status, RPC and pairing redemption over the tailnet.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/edotau/claude-code/internal/ops/remote/devices/proto"
)

// Client is one host; Token is empty at the host's tailnet level for the host's own user.
type Client struct {
	URL   string
	Token string
	HTTP  *http.Client
}

func New(url, token string) *Client {
	return &Client{URL: url, Token: token, HTTP: &http.Client{Timeout: 60 * time.Second}}
}

// Status reads GET /v1/status; it doubles as the reachability and admission check.
func (c *Client) Status(ctx context.Context) (proto.Status, error) {
	var out proto.Status
	err := c.do(ctx, http.MethodGet, "/v1/status", nil, &out)
	return out, err
}

// Call runs one RPC; id may be empty for read methods and must be stable across retries for drive methods.
func (c *Client) Call(ctx context.Context, method, id string, params, out any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	var response proto.RPCResponse
	request := proto.RPCRequest{Schema: proto.Schema, ID: id, Method: method, Params: raw}
	if err := c.do(ctx, http.MethodPost, "/v1/rpc", request, &response); err != nil {
		return err
	}
	if !response.OK {
		if response.Error != nil {
			return fmt.Errorf("%s: %s", response.Error.Code, response.Error.Message)
		}
		return errors.New("host returned an error without detail")
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(response.Result, out)
}

// Redeem trades a pairing link's one-time code for this machine's device token.
func (c *Client) Redeem(ctx context.Context, code, name string) (proto.PairResult, error) {
	var out proto.PairResult
	err := c.do(ctx, http.MethodPost, "/pair", proto.PairAccept{Schema: proto.Schema, Token: code, Name: name}, &out)
	return out, err
}

// RequestApproval starts an always-level connection; the returned token admits once the host approves.
func (c *Client) RequestApproval(ctx context.Context, name string) (proto.ApprovalTicket, error) {
	var out proto.ApprovalTicket
	err := c.do(ctx, http.MethodPost, "/approve", proto.ApprovalRequest{Schema: proto.Schema, Name: name}, &out)
	return out, err
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		// An admission failure is a top-level Error; an RPC refusal (scope) keeps its RPCResponse body for Call.
		var failure proto.Error
		if json.Unmarshal(data, &failure) == nil && failure.Code != "" {
			return fmt.Errorf("host %d %s: %s", resp.StatusCode, failure.Code, failure.Message)
		}
		if path != "/v1/rpc" {
			return fmt.Errorf("host returned HTTP %d", resp.StatusCode)
		}
	}
	return json.Unmarshal(data, out)
}
