package dialect

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

// Every fixture says "hi" for 11 input and 7 output tokens; its last frame carries the wire's terminal event.
var (
	wantText  = "hi"
	wantUsage = meter.Usage{InputTokens: 11, OutputTokens: 7}

	streamFixtures = []struct {
		wire   route.Wire
		frames []string
	}{
		{route.WireAnthropic, []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_fixture\",\"model\":\"fixture-sonnet\",\"usage\":{\"input_tokens\":11,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":7}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}},
		{route.WireOpenAI, []string{
			"data: {\"id\":\"chatcmpl-fixture\",\"model\":\"fixture-gpt\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n",
			"data: {\"id\":\"chatcmpl-fixture\",\"model\":\"fixture-gpt\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
			"data: {\"id\":\"chatcmpl-fixture\",\"model\":\"fixture-gpt\",\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7,\"total_tokens\":18}}\n\n",
			"data: [DONE]\n\n",
		}},
		{route.WireResponses, []string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_fixture\",\"model\":\"fixture-gpt\",\"status\":\"in_progress\"}}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"hi\"}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"model\":\"fixture-gpt\",\"status\":\"completed\",\"usage\":{\"input_tokens\":11,\"output_tokens\":7,\"total_tokens\":18}}}\n\n",
		}},
		{route.WireGemini, []string{
			"data: {\"responseId\":\"resp-fixture\",\"modelVersion\":\"fixture-gemini\",\"candidates\":[{\"index\":0,\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hi\"}]}}]}\n\n",
			"data: {\"responseId\":\"resp-fixture\",\"modelVersion\":\"fixture-gemini\",\"candidates\":[{\"index\":0,\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":11,\"candidatesTokenCount\":7,\"totalTokenCount\":18}}\n\n",
		}},
	}
)

// settled is what a caller learns from one stream: the bytes it relayed, the text and usage seen, and the verdict.
type settled struct {
	relayed string
	text    string
	usage   meter.Usage
	err     error
}

// settle taps a stream the way the ladder does: relay every byte, keep the last usage snapshot, then Finish.
func settle(c Codec, stream string) settled {
	var s settled
	tap := NewStreamTap(c, strings.NewReader(stream), func(ev msg.StreamEvent) {
		if ev.Kind == msg.EventTextDelta || ev.Kind == msg.EventContentStart {
			s.text += ev.Text
		}
		if ev.Usage != nil {
			s.usage = *ev.Usage
		}
	})
	raw, readErr := io.ReadAll(tap)
	s.relayed, s.err = string(raw), errors.Join(readErr, tap.Finish())
	return s
}

func codecFor(t *testing.T, wire route.Wire) Codec {
	t.Helper()
	c, err := DefaultRegistry().For(wire)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestStreamTapSettlement(t *testing.T) {
	for _, fx := range streamFixtures {
		c := codecFor(t, fx.wire)
		full := strings.Join(fx.frames, "")
		noTerminal := strings.Join(fx.frames[:len(fx.frames)-1], "")
		t.Run(string(fx.wire)+"/terminal event settles with usage", func(t *testing.T) {
			got := settle(c, full)
			if got.err != nil || got.usage != wantUsage || got.text != wantText {
				t.Fatalf("err = %v, usage = %+v, text = %q; want nil, %+v, %q", got.err, got.usage, got.text, wantUsage, wantText)
			}
			if got.relayed != full {
				t.Fatalf("tap changed the relayed bytes:\n%q\nwant\n%q", got.relayed, full)
			}
		})
		t.Run(string(fx.wire)+"/EOF before the terminal event is an error", func(t *testing.T) {
			got := settle(c, noTerminal)
			if !errors.Is(got.err, io.ErrUnexpectedEOF) {
				t.Fatalf("err = %v, want io.ErrUnexpectedEOF", got.err)
			}
			if got.relayed != noTerminal {
				t.Fatal("bytes already received were not relayed")
			}
		})
		t.Run(string(fx.wire)+"/EOF inside the terminal frame is an error", func(t *testing.T) {
			if got := settle(c, full[:len(full)-9]); got.err == nil {
				t.Fatal("a stream cut mid-frame settled as complete")
			}
		})
	}
}

func TestStreamTapErrorEventIsNeverSuccess(t *testing.T) {
	frames := streamFixtures[0].frames
	failed := frames[0] + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"overloaded\"}}\n\n"
	for _, stream := range []string{failed, failed + frames[len(frames)-1]} {
		if got := settle(codecFor(t, route.WireAnthropic), stream); got.err == nil {
			t.Fatalf("stream with an error event settled as complete: %q", stream)
		}
	}
}

func TestTranslateStreamAcrossWires(t *testing.T) {
	for _, up := range streamFixtures {
		for _, client := range streamFixtures {
			src, dst := codecFor(t, up.wire), codecFor(t, client.wire)
			full := strings.Join(up.frames, "")
			t.Run(string(up.wire)+" to "+string(client.wire), func(t *testing.T) {
				checkTranslated(t, src, dst, full)
			})
			t.Run(string(up.wire)+" to "+string(client.wire)+" truncated", func(t *testing.T) {
				var out bytes.Buffer
				cut := strings.Join(up.frames[:len(up.frames)-1], "")
				if _, err := TranslateStream(src, dst, strings.NewReader(cut), &out); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("TranslateStream error = %v, want io.ErrUnexpectedEOF", err)
				}
				if got := settle(dst, out.String()); got.err == nil {
					t.Fatalf("client received a terminal event for a truncated upstream:\n%s", out.String())
				}
			})
		}
	}
}

// checkTranslated relays one complete upstream stream and settles what the client received in its own wire.
func checkTranslated(t *testing.T, src, dst Codec, full string) {
	t.Helper()
	var out bytes.Buffer
	if _, err := TranslateStream(src, dst, strings.NewReader(full), &out); err != nil {
		t.Fatalf("TranslateStream: %v", err)
	}
	if src.Wire() == dst.Wire() && out.String() != full {
		t.Fatalf("same-wire relay changed bytes:\n%q", out.String())
	}
	got := settle(dst, out.String())
	if got.err != nil || got.usage != wantUsage || got.text != wantText {
		t.Fatalf("client stream: err = %v, usage = %+v, text = %q\n%s", got.err, got.usage, got.text, out.String())
	}
}
