package shared

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

// StreamDecoder owns its reader when it implements io.Closer.
type StreamDecoder interface {
	Next() (msg.StreamEvent, error)
	Close() error
}

// StreamEncoder flushes but does not close its caller-owned writer.
type StreamEncoder interface {
	Write(msg.StreamEvent) error
	Flush() error
	Close() error
}

// LossReporter exposes cumulative losses on a stream without changing the streaming method signatures.
type LossReporter interface{ Losses() loss.Report }

// Frame is one complete SSE event, including multiline data.
type Frame struct {
	Event string
	Data  []byte
}

var (
	colon       = []byte(":")
	space       = []byte(" ")
	scanBufPool = sync.Pool{New: func() any { b := make([]byte, 4096); return &b }}
	commonEvent = map[string]string{
		"content_block_delta": "content_block_delta", "content_block_start": "content_block_start",
		"content_block_stop": "content_block_stop", "message_start": "message_start",
		"message_delta": "message_delta", "message_stop": "message_stop", "ping": "ping",
	}
)

// Reader parses SSE frames, retaining the existing 32 MiB line limit.
type Reader struct {
	scan    *bufio.Scanner
	scanBuf *[]byte
	source  io.Reader
	closed  bool
	data    []byte
}

func NewReader(r io.Reader) *Reader {
	bp := scanBufPool.Get().(*[]byte)
	s := bufio.NewScanner(r)
	s.Buffer(*bp, 32*1024*1024)
	return &Reader{scan: s, scanBuf: bp, source: r}
}

// Next returns the next frame; its Data is valid only until the following call.
func (r *Reader) Next() (Frame, error) {
	var frame Frame
	hasData := false
	if r.closed {
		return frame, io.EOF
	}
	for r.scan.Scan() {
		line := r.scan.Bytes()
		if len(line) == 0 {
			if hasData {
				r.keep(frame.Data)
				return frame, nil
			}
			frame = Frame{}
		}
		key, value, _ := bytes.Cut(line, colon)
		value = bytes.TrimPrefix(value, space)
		switch string(key) {
		case "event":
			frame.Event = eventName(value)
		case "data":
			if hasData {
				frame.Data = append(frame.Data, '\n')
			} else {
				frame.Data = r.data[:0]
				hasData = true
			}
			frame.Data = append(frame.Data, value...)
		}
	}
	if err := r.scan.Err(); err != nil {
		return frame, err
	}
	if hasData {
		r.keep(frame.Data)
		return frame, nil
	}
	return frame, io.EOF
}

// maxKeptFrame bounds the buffer a Reader holds between frames, so one huge frame is not retained for a whole stream.
const maxKeptFrame = 256 << 10

func (r *Reader) keep(data []byte) {
	if cap(data) > maxKeptFrame {
		data = nil
	}
	r.data = data
}

// eventName returns a shared string for common SSE event names so each frame avoids a copy.
func eventName(b []byte) string {
	if s, ok := commonEvent[string(b)]; ok {
		return s
	}
	return string(b)
}

func (r *Reader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if r.scanBuf != nil {
		if cap(*r.scanBuf) <= 64<<10 {
			scanBufPool.Put(r.scanBuf)
		}
		r.scanBuf = nil
	}
	if c, ok := r.source.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// Decoder queues all events produced by a frame and propagates transport errors without a synthetic success.
type Decoder struct {
	Reader  *Reader
	Decode  func(Frame) ([]msg.StreamEvent, error)
	Report  *loss.Report
	queue   []msg.StreamEvent
	stopped bool
}

func (d *Decoder) Next() (msg.StreamEvent, error) {
	for len(d.queue) == 0 {
		if d.stopped {
			return msg.StreamEvent{}, io.EOF
		}
		f, err := d.Reader.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return msg.StreamEvent{}, err
		}
		d.queue, err = d.Decode(f)
		if err != nil {
			return msg.StreamEvent{}, err
		}
	}
	ev := d.queue[0]
	d.queue = d.queue[1:]
	if ev.Kind == msg.EventMessageStop {
		d.stopped = true
	}
	return ev, nil
}

func (d *Decoder) Close() error        { d.stopped = true; return d.Reader.Close() }
func (d *Decoder) Losses() loss.Report { return d.Report.With() }

// Writer makes write failures sticky and supports both buffered and HTTP flushers.
type Writer struct {
	target io.Writer
	buf    []byte
	err    error
	closed bool
}

func NewWriter(w io.Writer) *Writer { return &Writer{target: w} }

func (w *Writer) Frame(event string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return w.Raw(event, string(b))
}

func (w *Writer) Raw(event, data string) error {
	if w.err != nil {
		return w.err
	}
	if w.closed {
		return io.ErrClosedPipe
	}
	w.buf = w.buf[:0]
	if event != "" {
		w.buf = append(w.buf, "event: "...)
		w.buf = append(w.buf, event...)
		w.buf = append(w.buf, '\n')
	}
	for line := range strings.SplitSeq(data, "\n") {
		w.buf = append(w.buf, "data: "...)
		w.buf = append(w.buf, line...)
		w.buf = append(w.buf, '\n')
	}
	w.buf = append(w.buf, '\n')
	n, err := w.target.Write(w.buf)
	w.err = err
	if n != len(w.buf) && w.err == nil {
		w.err = io.ErrShortWrite
	}
	if cap(w.buf) > maxKeptFrame {
		w.buf = nil
	}
	return w.err
}

func (w *Writer) Flush() error {
	if w.err != nil {
		return w.err
	}
	switch f := w.target.(type) {
	case interface{ Flush() error }:
		w.err = f.Flush()
	case interface{ Flush() }:
		f.Flush()
	}
	return w.err
}

func (w *Writer) Close() error { err := w.Flush(); w.closed = true; return err }

// Encoder couples wire-specific state to common flushing and loss reporting.
type Encoder struct {
	Writer *Writer
	Encode func(msg.StreamEvent) error
	Report *loss.Report
	closed bool
}

func (e *Encoder) Write(ev msg.StreamEvent) error {
	if e.closed {
		return io.ErrClosedPipe
	}
	return e.Encode(ev)
}
func (e *Encoder) Flush() error        { return e.Writer.Flush() }
func (e *Encoder) Close() error        { e.closed = true; return e.Writer.Close() }
func (e *Encoder) Losses() loss.Report { return e.Report.With() }

// IsEOF lets translation callers distinguish normal exhaustion from upstream read failures.
func IsEOF(err error) bool { return errors.Is(err, io.EOF) }
