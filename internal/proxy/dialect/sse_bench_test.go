package dialect

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func BenchmarkRelaySameWireSSE(b *testing.B) {
	codec, err := DefaultRegistry().For(route.WireAnthropic)
	if err != nil {
		b.Fatal(err)
	}
	var sb strings.Builder
	sb.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"claude-sonnet-5-5\",\"usage\":{\"input_tokens\":100}}}\n\n")
	for range 32 {
		sb.WriteString("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"streaming token chunk \"}}\n\n")
	}
	sb.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	payload := []byte(sb.String())

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for range b.N {
		if _, err := TranslateStream(codec, codec, bytes.NewReader(payload), io.Discard); err != nil {
			b.Fatal(err)
		}
	}
}
