package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"
)

const (
	tailscaleKeysURL = "https://api.tailscale.com/api/v2/tailnet/-/keys"
	// authKeyLife bounds a minted join key: long enough to run `tailscale up` once.
	authKeyLife    = 5 * time.Minute
	authKeyTimeout = 20 * time.Second
)

// authKeyRequest is the Tailscale API's body for one auth key.
type authKeyRequest struct {
	Capabilities struct {
		Devices struct {
			Create struct {
				Reusable      bool `json:"reusable"`
				Ephemeral     bool `json:"ephemeral"`
				Preauthorized bool `json:"preauthorized"`
			} `json:"create"`
		} `json:"devices"`
	} `json:"capabilities"`
	ExpirySeconds int    `json:"expirySeconds"`
	Description   string `json:"description"`
}

// NeedsSignIn reports that this node is signed out of the tailnet, so joining needs a browser or an auth key.
func (c *Client) NeedsSignIn(ctx context.Context) (bool, error) {
	st, err := c.readStatus(ctx)
	if err != nil {
		return false, err
	}
	return st.BackendState == "NeedsLogin" || st.BackendState == "NoState", nil
}

// ConnectWithToken joins the tailnet with a single-use key minted by an API token; the key reaches tailscale on stdin.
func (c *Client) ConnectWithToken(ctx context.Context, httpc *http.Client, token string, args []string, s Streams) error {
	bin, err := c.tailscaleBinary()
	if err != nil {
		return err
	}
	key, err := mintAuthKey(ctx, httpc, token)
	if err != nil {
		return err
	}
	defer clear(key)
	cmd := exec.CommandContext(ctx, bin, append(args, AuthKeyStdin)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(key), s.Stdout, s.Stderr
	cmd.WaitDelay = c.opts.Grace
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("tailscale up: %w", err)
	}
	return nil
}

// AuthKeyStdin makes `tailscale up` read its key from stdin, so no argv or file ever holds it.
const AuthKeyStdin = "--auth-key=file:/dev/stdin"

func mintAuthKey(ctx context.Context, httpc *http.Client, token string) ([]byte, error) {
	var body authKeyRequest
	body.Capabilities.Devices.Create.Preauthorized = true
	body.ExpirySeconds, body.Description = int(authKeyLife.Seconds()), "claude-code connect"
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, authKeyTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tailscaleKeysURL, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(token, "")
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("create auth key: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, fmt.Errorf("create auth key: %w", err)
	}
	defer clear(data)
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("create auth key: the API token is expired or lacks access (HTTP %d)", resp.StatusCode)
	case resp.StatusCode/100 != 2:
		return nil, fmt.Errorf("create auth key: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(data, &out); err != nil || !strings.HasPrefix(out.Key, "tskey-auth-") {
		return nil, errors.New("create auth key: unexpected reply")
	}
	return []byte(out.Key), nil
}
