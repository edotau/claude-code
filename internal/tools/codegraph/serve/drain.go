package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The SDK drops in-flight replies at reader EOF, so piped stdin would get no answers; EOF waits for pending replies.

// wireMsg is the part of a JSON-RPC message needed to pair requests with responses.
type wireMsg struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		RequestID json.RawMessage `json:"requestId"`
	} `json:"params"`
}

// pending is the set of client request ids that have not been answered yet.
type pending struct {
	mu      sync.Mutex
	ids     map[string]struct{}
	changed chan struct{}
}

func newPending() *pending {
	return &pending{ids: map[string]struct{}{}, changed: make(chan struct{}, 1)}
}

func (p *pending) add(id string) {
	p.mu.Lock()
	p.ids[id] = struct{}{}
	p.mu.Unlock()
}

func (p *pending) done(id string) {
	p.mu.Lock()
	delete(p.ids, id)
	p.mu.Unlock()
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

// wait returns once nothing is pending or ctx ends.
func (p *pending) wait(ctx context.Context) {
	for {
		p.mu.Lock()
		n := len(p.ids)
		p.mu.Unlock()
		if n == 0 {
			return
		}
		select {
		case <-p.changed:
		case <-ctx.Done():
			return
		}
	}
}

// decodeLine returns the messages of one line: a single object or a batch array; unparsable lines give none.
func decodeLine(line []byte) []wireMsg {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil
	}
	if line[0] == '[' {
		var batch []wireMsg
		if json.Unmarshal(line, &batch) != nil {
			return nil
		}
		return batch
	}
	var m wireMsg
	if json.Unmarshal(line, &m) != nil {
		return nil
	}
	return []wireMsg{m}
}

func idKey(raw json.RawMessage) string {
	return string(bytes.TrimSpace(raw))
}

// isSet reports a present, non-null id.
func isSet(raw json.RawMessage) bool {
	k := idKey(raw)
	return k != "" && k != "null"
}

// noteInbound records requests as pending and clears requests the client cancelled, which get no reply.
func (p *pending) noteInbound(line []byte) {
	for _, m := range decodeLine(line) {
		switch {
		case m.Method == "notifications/cancelled" && isSet(m.Params.RequestID):
			p.done(idKey(m.Params.RequestID))
		case m.Method != "" && isSet(m.ID):
			p.add(idKey(m.ID))
		}
	}
}

// noteOutbound clears requests answered by a response line; server-initiated requests carry a method and are skipped.
func (p *pending) noteOutbound(line []byte) {
	for _, m := range decodeLine(line) {
		if m.Method == "" && isSet(m.ID) {
			p.done(idKey(m.ID))
		}
	}
}

// drainTransport builds an IOTransport over in and out that delays EOF until pending requests are answered.
func drainTransport(ctx context.Context, in io.Reader, out io.Writer) *mcp.IOTransport {
	p := newPending()
	pr, pw := io.Pipe()
	go pump(ctx, p, in, pw)
	return &mcp.IOTransport{Reader: pr, Writer: &trackingWriter{w: out, p: p}}
}

// pump copies in to pw line by line; on EOF or a read error it waits for replies, then closes pw with that error.
func pump(ctx context.Context, p *pending, in io.Reader, pw *io.PipeWriter) {
	br := bufio.NewReader(in)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			p.noteInbound(line)
			if _, werr := pw.Write(line); werr != nil {
				return
			}
		}
		if err != nil {
			p.wait(ctx)
			pw.CloseWithError(err)
			return
		}
	}
}

// trackingWriter forwards the server's output and marks each complete response line as answered.
type trackingWriter struct {
	mu  sync.Mutex
	w   io.Writer
	p   *pending
	buf []byte
}

func (t *trackingWriter) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n, err := t.w.Write(b)
	t.buf = append(t.buf, b[:n]...)
	for {
		i := bytes.IndexByte(t.buf, '\n')
		if i < 0 {
			break
		}
		t.p.noteOutbound(t.buf[:i])
		t.buf = t.buf[i+1:]
	}
	return n, err
}

// Close leaves the caller's writer open; the caller owns it.
func (t *trackingWriter) Close() error { return nil }
