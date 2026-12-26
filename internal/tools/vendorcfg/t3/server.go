package t3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// rpcProtocol is the orchestration protocol this client speaks; T3 refuses a socket that names another.
const rpcProtocol = "2"

// sessionLabel names the short-lived token in T3's list of connections.
const sessionLabel = "claude-code configure t3"

const (
	rpcTimeout = 30 * time.Second
	readLimit  = 16 << 20
)

// server is the T3 server that owns a data folder.
type server struct {
	dir  string
	addr string
}

// conn is one authorized socket to a T3 server.
type conn struct {
	server  server
	ws      *websocket.Conn
	session string
	next    int
}

// findServer reads the address T3 records for dir and reports whether it answers.
func findServer(dir string) (server, bool) {
	s := server{dir: dir}
	doc, err := readDoc(filepath.Join(dir, "userdata", "server-runtime.json"))
	port, ok := doc["port"].(float64)
	if err != nil || !ok {
		return s, false
	}
	s.addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	c, err := net.DialTimeout("tcp", s.addr, time.Second)
	if err != nil {
		return s, false
	}
	return s, c.Close() == nil
}

func (s server) run(ctx context.Context, args ...string) ([]byte, error) {
	bin, _ := host.ResolveTool("t3")
	if bin == "" {
		return nil, errors.New("the t3 command is not installed (T3 Code: Settings, or t3 install)")
	}
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	res, err := proc.Run(ctx, proc.Spec{Name: bin, Args: append(args, "--base-dir", s.dir)})
	if err != nil {
		return nil, fmt.Errorf("t3 %s: %w: %s", args[0], err, strings.TrimSpace(string(res.Stderr)))
	}
	return res.Stdout, nil
}

// open signs in with a five-minute token that may change settings and providers and nothing else.
func (s server) open(ctx context.Context) (*conn, error) {
	out, err := s.run(ctx, "auth", "session", "issue", "--scope", "orchestration:read", "--scope", "settings:write",
		"--scope", "providers:manage", "--ttl", "5m", "--label", sessionLabel, "--json")
	if err != nil {
		return nil, err
	}
	var issued struct {
		SessionID string `json:"sessionId"`
		Token     string `json:"token"`
	}
	if err := json.Unmarshal(out, &issued); err != nil || issued.Token == "" {
		return nil, errors.New("t3 auth session issue returned no token")
	}
	c := &conn{server: s, session: issued.SessionID}
	ticket, err := s.ticket(ctx, issued.Token)
	if err != nil {
		c.close()
		return nil, err
	}
	q := url.Values{"orchestrationProtocol": {rpcProtocol}, "wsTicket": {ticket}}
	c.ws, _, err = websocket.Dial(ctx, "ws://"+s.addr+"/ws?"+q.Encode(), nil)
	if err != nil {
		c.close()
		return nil, errors.New("T3 refused the settings connection; its version may speak a newer protocol")
	}
	c.ws.SetReadLimit(readLimit)
	return c, nil
}

func (s server) ticket(ctx context.Context, token string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+s.addr+"/api/auth/websocket-ticket/rpc", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	var body struct {
		Ticket string `json:"ticket"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil || body.Ticket == "" {
		return "", fmt.Errorf("T3 issued no connection ticket (HTTP %d)", res.StatusCode)
	}
	return body.Ticket, nil
}

// close ends the socket and revokes the token it was opened with, even when ctx of the work was canceled.
func (c *conn) close() {
	if c.ws != nil {
		_ = c.ws.Close(websocket.StatusNormalClosure, "")
	}
	_, _ = c.server.run(context.Background(), "auth", "session", "revoke", c.session)
}

func (c *conn) updateSettings(ctx context.Context, payload map[string]any) error {
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	c.next++
	id := strconv.Itoa(c.next)
	if err := wsjson.Write(ctx, c.ws, map[string]any{"_tag": "Request", "id": id, "tag": "server.updateSettings",
		"payload": payload, "headers": []any{}}); err != nil {
		return err
	}
	for {
		_, raw, err := c.ws.Read(ctx)
		if err != nil {
			return err
		}
		done, err := readReply(raw, id)
		if done || err != nil {
			return err
		}
	}
}

// rpcReply is one message of T3's socket; Exit is set on the answer to a request.
type rpcReply struct {
	Tag       string `json:"_tag"`
	RequestID string `json:"requestId"`
	Exit      struct {
		Tag   string          `json:"_tag"`
		Cause json.RawMessage `json:"cause"`
	} `json:"exit"`
}

// readReply reports whether raw, one message or a list of them, answers request id, and the failure it names.
func readReply(raw []byte, id string) (bool, error) {
	var replies []rpcReply
	if json.Unmarshal(raw, &replies) != nil {
		var one rpcReply
		if err := json.Unmarshal(raw, &one); err != nil {
			return false, err
		}
		replies = []rpcReply{one}
	}
	for _, r := range replies {
		switch {
		case r.Tag == "Defect":
			return true, errors.New("T3 rejected the request")
		case r.Tag != "Exit" || r.RequestID != id:
			continue
		case r.Exit.Tag != "Success":
			return true, fmt.Errorf("T3 refused the change: %.300s", r.Exit.Cause)
		}
		return true, nil
	}
	return false, nil
}
