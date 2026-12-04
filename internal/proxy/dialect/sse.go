package dialect

import (
	"io"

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

// TranslateStream flushes each write; cross-wire decoding closes r when it implements io.Closer.
func TranslateStream(src, dst Codec, r io.Reader, w io.Writer) (rep loss.Report, err error) {
	if src.Wire() == dst.Wire() {
		_, err = io.Copy(relayWriter{w}, r)
		return rep, err
	}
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
	for {
		ev, readErr := dec.Next()
		if shared.IsEOF(readErr) {
			return rep, nil
		}
		if readErr != nil {
			return rep, readErr
		}
		if !portableEvent(&ev, src.Wire(), dst.Wire(), &rep) {
			continue
		}
		if err = enc.Write(ev); err != nil {
			return rep, err
		}
		if err = enc.Flush(); err != nil {
			return rep, err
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

type relayWriter struct{ target io.Writer }

func (w relayWriter) Write(p []byte) (int, error) {
	n, err := w.target.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return n, err
	}
	return n, shared.NewWriter(w.target).Flush()
}
