package pi

import (
	"bufio"
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
)

func TestPiLiveArgv(t *testing.T) {
	orig := []string{"--mode", "json", "--model", "claude-haiku", "--", "hello"}
	got := rpcArgv(orig)
	want := []string{"--mode", "rpc", "--model", "claude-haiku"}
	if !slices.Equal(got, want) {
		t.Fatalf("rpcArgv = %q, want %q", got, want)
	}
	if orig[1] != "json" {
		t.Fatalf("rpcArgv mutated input: %q", orig)
	}
}

func TestPiLiveWriteFrames(t *testing.T) {
	b := &piLive{}
	var buf bytes.Buffer
	for _, err := range []error{
		b.WriteTurn(&buf, "first"),
		b.WriteSteer(&buf, "redirect"),
		b.WriteTurn(&buf, "second"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	want := []map[string]string{
		{"id": "turn-1", "type": "prompt", "message": "first"},
		{"type": "steer", "message": "redirect"},
		{"id": "turn-2", "type": "prompt", "message": "second"},
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != len(want) {
		t.Fatalf("got %d lines, want %d: %q", len(lines), len(want), buf.String())
	}
	for i, line := range lines {
		var got map[string]string
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatalf("line %d invalid json %q: %v", i, line, err)
		}
		for k, v := range want[i] {
			if got[k] != v {
				t.Errorf("line %d %q = %q, want %q", i, k, got[k], v)
			}
		}
	}
}

func checkPiTurn(t *testing.T, got wire.Result, answer, model string, inTok, outTok int) {
	t.Helper()
	if got.Answer != answer || got.Model != model || got.Usage.InputTokens != inTok || got.Usage.OutputTokens != outTok {
		t.Fatalf("turn = %+v, want answer=%q model=%q usage=%d/%d", got, answer, model, inTok, outTok)
	}
}

func TestPiLiveParseMultiTurn(t *testing.T) {
	stream := strings.Join([]string{
		`{"id":"turn-1","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`,
		`{"type":"response","command":"steer","success":true,"data":{"disposition":"queued"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"one"}}`,
		`{"type":"message_end","message":{"role":"assistant","model":"test-model","stopReason":"stop","usage":{"input":10,"output":2}}}`,
		`{"type":"agent_settled","aborted":false}`,
		`{"id":"turn-2","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"two"}}`,
		`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"input":20,"output":4}}}`,
		`{"type":"agent_settled","aborted":false}`,
	}, "\n") + "\n"

	cleaned := 0
	b := &piLive{model: "fallback-model", cleanup: func() { cleaned++ }}
	dec := bufio.NewReader(strings.NewReader(stream))

	r1, err := b.Parse(dec, &collectSink{}, nil)
	if err != nil {
		t.Fatalf("turn 1 error: %v", err)
	}
	checkPiTurn(t, r1, "one", "test-model", 10, 2)
	r2, err := b.Parse(dec, &collectSink{}, nil)
	if err != nil {
		t.Fatalf("turn 2 error: %v", err)
	}
	checkPiTurn(t, r2, "two", "fallback-model", 20, 4)
	_ = b.Close()
	_ = b.Close()
	if cleaned != 1 {
		t.Fatalf("cleanup called %d times, want 1", cleaned)
	}
}

func TestPiLiveParseEdgeDispositions(t *testing.T) {
	cases := []struct {
		name      string
		stream    string
		wantErr   bool
		wantBound bool
	}{
		{
			name:      "rejected_prompt",
			stream:    `{"id":"turn-1","type":"response","command":"prompt","success":false,"error":"busy"}` + "\n",
			wantErr:   true,
			wantBound: true,
		},
		{
			name: "settled_model_error",
			stream: `{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"boom"}}` + "\n" +
				`{"type":"agent_settled","aborted":false}` + "\n",
			wantErr:   true,
			wantBound: true,
		},
		{
			name:    "handled_extension_command",
			stream:  `{"id":"turn-1","type":"response","command":"prompt","success":true,"data":{"disposition":"handled"}}` + "\n",
			wantErr: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := &piLive{}
			_, err := b.Parse(bufio.NewReader(strings.NewReader(tc.stream)), &collectSink{}, nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr=%v", err, tc.wantErr)
			}
			if tc.wantBound && !agent.IsResultError(err) {
				t.Fatalf("err %v is not wire.ResultError; live session would tear down unnecessarily", err)
			}
		})
	}
}
