package redact

import (
	"bytes"
	"io"
	"strings"
	"sync"
)

const writerWindow = 32 * 1024
const pemBeginMarker = "-----BEGIN "

// Undecidable tails can exceed the normal window: releasing an unfinished secret would leak it.
type MaskingWriter struct {
	mu       sync.Mutex
	dst      io.Writer
	scrubber *Scrubber
	pending  []byte
	err      error
}

func NewMaskingWriter(dst io.Writer, scrubber *Scrubber) *MaskingWriter {
	if scrubber == nil {
		scrubber = NewScrubber()
	}
	return &MaskingWriter{dst: dst, scrubber: scrubber}
}

func (w *MaskingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	w.pending = append(w.pending, p...)
	cut := bytes.LastIndexByte(w.pending, '\n') + 1
	if len(w.pending) >= writerWindow {
		cut = len(w.pending)
	}
	if cut > 0 {
		in := string(w.pending)
		cut = w.scrubber.safeCut(in, cut)
		if cut > 0 {
			w.emit(w.scrubber.String(in[:cut]), cut)
		}
	}
	return len(p), w.err
}

// Flush ends a logical stream; callers must not split a secret across an explicit Flush boundary.
func (w *MaskingWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	in := string(w.pending)
	// A truncated private-key block is still sensitive, even without its closing delimiter.
	w.emit(replaceSpans(in, w.scrubber.spans(in, true)), len(w.pending))
	return w.err
}

func (w *MaskingWriter) emit(out string, consumed int) {
	if len(out) > 0 {
		n, err := io.WriteString(w.dst, out)
		if err == nil && n != len(out) {
			err = io.ErrShortWrite
		}
		if err != nil {
			// A sticky error prevents retrying a partially emitted replacement and duplicating output.
			w.err = err
			return
		}
	}
	remaining := copy(w.pending, w.pending[consumed:])
	clear(w.pending[remaining:])
	w.pending = w.pending[:remaining]
}

func (s *Scrubber) safeCut(in string, cut int) int {
	cut = min(cut, suffixPrefixStart(in, pemBeginMarker))
	for _, prefix := range tokenPrefixes {
		cut = min(cut, suffixPrefixStart(in, prefix))
	}
	for _, value := range s.values {
		cut = min(cut, suffixPrefixStart(in, value))
	}
	cut = min(cut, unfinishedHeaderStart(in), openPEMStart(in))
	for _, pair := range tokenPattern.FindAllStringIndex(in, -1) {
		if pair[1] == len(in) {
			cut = min(cut, pair[0])
		}
	}
	for _, span := range s.spans(in, false) {
		if span.start < cut && span.end > cut {
			cut = span.start
		}
	}
	return cut
}

func suffixPrefixStart(in, secret string) int {
	for offset := max(0, len(in)-len(secret)+1); offset < len(in); {
		index := strings.IndexByte(in[offset:], secret[0])
		if index < 0 {
			break
		}
		start := offset + index
		if strings.HasPrefix(secret, in[start:]) {
			return start
		}
		offset = start + 1
	}
	return len(in)
}

func unfinishedHeaderStart(in string) int {
	start := strings.LastIndex(in, pemBeginMarker)
	if start < 0 {
		return len(in)
	}
	tail := in[start+len(pemBeginMarker):]
	if !strings.ContainsAny(tail, "\r\n") && !strings.Contains(tail, "-----") {
		return start
	}
	return len(in)
}

func openPEMStart(in string) int {
	for offset := 0; offset < len(in); {
		begin := pemBeginPattern.FindStringIndex(in[offset:])
		if begin == nil {
			break
		}
		body := offset + begin[1]
		end := pemEndPattern.FindStringIndex(in[body:])
		if end == nil {
			return offset + begin[0]
		}
		offset = body + end[1]
	}
	return len(in)
}
