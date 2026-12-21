package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	ipcDialTimeout  = 50 * time.Millisecond
	ipcReplyTimeout = 5 * time.Second
	ipcMaxFrameSize = 16 << 20
)

type ipcHookRequest struct {
	Schema int            `json:"schema"`
	ID     int64          `json:"id"`
	Op     string         `json:"op"`
	Args   ipcHookPayload `json:"args"`
}

type ipcHookPayload struct {
	Agent     string          `json:"agent,omitempty"`
	Event     string          `json:"event"`
	Payload   json.RawMessage `json:"payload"`
	TimeoutMS int64           `json:"timeout_ms"`
	OwnerPID  int             `json:"owner_pid,omitempty"`
}

type ipcHookReply struct {
	OK     bool `json:"ok"`
	Result struct {
		Raw      string   `json:"raw"`
		Warnings []string `json:"warnings"`
	} `json:"result"`
}

// tryDaemonIPC forwards one hook invocation to the warm proxy daemon socket, falling back on any env override or fault.
func tryDaemonIPC(stateDir, agent, eventName string, raw []byte, stdout, stderr io.Writer) bool {
	if eventName == "" || eventName == "SessionStart" || ipcBypassEnv() {
		return false
	}
	sock := filepath.Join(stateDir, "ipc.sock")
	conn, err := net.DialTimeout("unix", sock, ipcDialTimeout)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(ipcReplyTimeout))
	payload := json.RawMessage(raw)
	if len(strings.TrimSpace(string(raw))) == 0 || !json.Valid(raw) {
		payload = json.RawMessage("{}")
	}
	req := ipcHookRequest{
		Schema: 1, ID: 1, Op: "hook_raw",
		Args: ipcHookPayload{
			Agent: agent, Event: eventName, Payload: payload,
			TimeoutMS: ipcReplyTimeout.Milliseconds(), OwnerPID: os.Getppid(),
		},
	}
	frame, err := json.Marshal(req)
	if err != nil {
		return false
	}
	if _, err := conn.Write(append(frame, '\n')); err != nil {
		return false
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 16<<10), ipcMaxFrameSize)
	if !sc.Scan() {
		return false
	}
	var reply ipcHookReply
	if json.Unmarshal(sc.Bytes(), &reply) != nil || !reply.OK {
		return false
	}
	for _, w := range reply.Result.Warnings {
		warn(stderr, "%s", w)
	}
	emit(stdout, stderr, []byte(reply.Result.Raw))
	return true
}

func ipcBypassEnv() bool {
	for _, key := range []string{
		"CLAUDE_CODE_HOOK_NO_IPC", "CLAUDE_CODE_STATE_DIR", "CLAUDE_CONFIG_DIR",
		"CODEMODE", "CLAUDE_CODE_SCAN_GATE", "CLAUDE_CODE_DISPATCH_ID",
		"CLAUDE_CODE_TASK_OWNER", "OPENCODE_AUTO_APPROVE", "CLAUDE_CODE_DOC_SWEEP",
		"CLAUDE_CODE_COMPACT",
	} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}
