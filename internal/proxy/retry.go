package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/httpx"
)

// RetryPath is the daemon's opencode failure-retry route, behind the same secret check as SessionPath.
const RetryPath = "/internal/opencode/retry"

// RetryRequest asks the daemon to retry failed dispatch ID in Repo on the first healthy Databricks row.
type RetryRequest struct {
	ID   string `json:"id"`
	Repo string `json:"repo,omitempty"`
}

// RetryReply names the healthy Databricks row the retry started on.
type RetryReply struct {
	Row string `json:"row,omitempty"`
}

// retryAskTimeout bounds the hook's POST to the daemon so dispatch-failure stays fast.
const retryAskTimeout = 300 * time.Millisecond

// RetryDispatch asks the running daemon to retry a failed dispatch on the opencode pair; it never starts a daemon.
func RetryDispatch(ctx context.Context, in RetryRequest) (RetryReply, error) {
	st, err := readLiveState()
	if err != nil {
		return RetryReply{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, retryAskTimeout)
	defer cancel()
	if err := verifyHolder(ctx, st); err != nil {
		return RetryReply{}, err
	}
	secret, err := ClientSecret()
	if err != nil {
		return RetryReply{}, err
	}
	return sendRetry(ctx, Base(st.Port)+RetryPath, secret, in)
}

func sendRetry(ctx context.Context, url, secret string, in RetryRequest) (RetryReply, error) {
	raw, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return RetryReply{}, err
	}
	req.Header.Set("X-Api-Key", secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpx.Client.Do(req)
	if err != nil {
		return RetryReply{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		var body struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.NewDecoder(resp.Body).Decode(&body) == nil && body.Error.Message != "" {
			return RetryReply{}, errors.New(strings.TrimPrefix(body.Error.Message, "proxy: retry: "))
		}
		return RetryReply{}, fmt.Errorf("proxy %s: %s", RetryPath, resp.Status)
	}
	var out RetryReply
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return RetryReply{}, err
	}
	return out, nil
}
