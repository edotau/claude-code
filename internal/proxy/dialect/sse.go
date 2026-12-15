package dialect

import (
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

// StreamLosses snapshots losses from built-in decoders and encoders; third-party codecs may omit reporting.
func StreamLosses(stream any) loss.Report {
	if r, ok := stream.(LossReporter); ok {
		return r.Losses()
	}
	return loss.Report{}
}

// TranslateStream flushes each write and closes r across wires; tools are the offered ones a model may call in text.
func TranslateStream(src, dst Codec, r io.Reader, w io.Writer, tools ...msg.ToolDef) (rep loss.Report, err error) {
	if src.Wire() == dst.Wire() {
		return rep, relaySameWire(src, r, w)
	}
	return recodeStream(src, dst, r, w, tools)
}

// NormalizeStream decodes a stream and writes it again on its own wire (see NormalizeResponse).
func NormalizeStream(c Codec, r io.Reader, w io.Writer, tools ...msg.ToolDef) (loss.Report, error) {
	rep, err := recodeStream(c, c, r, w, tools)
	shared.Note(&rep, c.Wire(), "stream.content", loss.Degraded, "reply written again in the wire's plain shape")
	return rep, err
}

func recodeStream(src, dst Codec, r io.Reader, w io.Writer, tools []msg.ToolDef) (rep loss.Report, err error) {
	dec, enc := src.NewStreamDecoder(r), dst.NewStreamEncoder(w)
	defer func() {
		rep = rep.With(StreamLosses(dec).Items...).With(StreamLosses(enc).Items...)
		closeErr := dec.Close()
		flushErr := enc.Close()
		if err == nil {
			err = closeErr
		}
		if err == nil {
			err = flushErr
		}
	}()
	written := textCall{tools: tools}
	for {
		next, readErr := dec.Next()
		if shared.IsEOF(readErr) {
			return rep, nil
		}
		if readErr != nil {
			return rep, readErr
		}
		for _, ev := range written.pass(next) {
			if !portableEvent(&ev, src.Wire(), dst.Wire(), &rep) {
				continue
			}
			if err = enc.Write(ev); err != nil {
				return rep, err
			}
		}
		if err = enc.Flush(); err != nil {
			return rep, err
		}
	}
}

var relayBufPool = sync.Pool{New: func() any { b := make([]byte, 32*1024); return &b }}

// The tap validates termination without re-encoding or dropping any same-wire bytes.
func relaySameWire(c Codec, r io.Reader, w io.Writer) error {
	tap, ok := r.(*StreamTap)
	if !ok || tap.wire != c.Wire() {
		tap = NewStreamTap(c, r, nil)
	}
	bp := relayBufPool.Get().(*[]byte)
	defer relayBufPool.Put(bp)
	_, err := io.CopyBuffer(newRelayWriter(w), tap, *bp)
	return errors.Join(err, tap.Finish())
}

// StreamTap observes a copy of the wire; Finish joins its decoder before exposing the terminal error.
type StreamTap struct {
	src  io.Reader
	wire route.Wire
	pw   *io.PipeWriter
	done chan struct{}
	err  error
}

// The observer runs serially on the decoder goroutine; its state is safe to read after Finish returns.
func NewStreamTap(c Codec, r io.Reader, observe func(msg.StreamEvent)) *StreamTap {
	pr, pw := io.Pipe()
	t := &StreamTap{src: r, wire: c.Wire(), pw: pw, done: make(chan struct{})}
	go t.run(c.NewStreamDecoder(pr), pr, observe)
	return t
}

// Read copies each chunk to the decoder pipe; once decoding ends, pipe errors are swallowed to keep the relay's bytes.
func (t *StreamTap) Read(p []byte) (int, error) {
	n, err := t.src.Read(p)
	if n > 0 {
		_, _ = t.pw.Write(p[:n])
	}
	return n, err
}

// Finish is idempotent and must be called after reading stops, including on client write failures.
func (t *StreamTap) Finish() error {
	_ = t.pw.Close()
	<-t.done
	return t.err
}

func (t *StreamTap) run(dec StreamDecoder, pr *io.PipeReader, observe func(msg.StreamEvent)) {
	defer close(t.done)
	defer func() { _ = pr.Close() }()
	defer func() { t.err = errors.Join(t.err, dec.Close()) }()
	stopped := false
	for {
		ev, err := dec.Next()
		if err != nil {
			if errors.Is(err, io.EOF) && !stopped {
				err = io.ErrUnexpectedEOF
			}
			if !errors.Is(err, io.EOF) {
				t.err = errors.Join(t.err, err)
			}
			return
		}
		if ev.Kind == msg.EventMessageStop {
			stopped = true
		}
		if ev.Kind == msg.EventError {
			t.err = errors.New("upstream stream error")
		}
		if observe != nil {
			observe(ev)
		}
	}
}

func portableEvent(ev *msg.StreamEvent, src, dst route.Wire, rep *loss.Report) bool {
	if src == dst {
		return true
	}
	if ev.Signature != "" {
		shared.Note(rep, dst, "thinking.signature", loss.Dropped, "signatures cannot cross wire boundaries")
		ev.Signature = ""
	}
	if dst == route.WireAnthropic && (ev.Kind == msg.EventThinkingDelta || ev.Thinking != "") {
		shared.Note(rep, dst, "thinking", loss.Dropped, "Anthropic requires its own signed thinking blocks")
		return false
	}
	return true
}

type relayWriter struct {
	target io.Writer
	flush  func() error
}

func newRelayWriter(w io.Writer) relayWriter {
	switch f := w.(type) {
	case interface{ Flush() error }:
		return relayWriter{target: w, flush: f.Flush}
	case http.Flusher:
		return relayWriter{target: w, flush: func() error { f.Flush(); return nil }}
	default:
		return relayWriter{target: w}
	}
}

func (w relayWriter) Write(p []byte) (int, error) {
	n, err := w.target.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil || w.flush == nil {
		return n, err
	}
	return n, w.flush()
}
