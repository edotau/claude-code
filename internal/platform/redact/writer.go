package redact

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"unsafe"
)

const writerWindow = 32 * 1024
const pemBeginMarker = "-----BEGIN "

// pemEndKeep covers the longest END delimiter, so one split across writes is still found.
const pemEndKeep = len("-----END ") + maxPEMLabel + len(" PRIVATE KEY-----")

type maskState int

const (
	maskNone  maskState = iota
	maskToken           // inside a token whose replacement is already written; its tail is dropped as it arrives
	maskPEM             // inside a private-key block whose replacement is already written
)

// MaskingWriter holds at most writerWindow plus one write: an open token or PEM body is dropped, never buffered.
type MaskingWriter struct {
	mu       sync.Mutex
	dst      io.Writer
	scrubber *Scrubber
	pending  []byte
	state    maskState
	sigOpen  bool // the open token is a session token that has not reached its ".<hmac>" part yet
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
	for w.err == nil && len(w.pending) > 0 {
		done := true
		switch w.state {
		case maskToken:
			done = !w.skipToken()
		case maskPEM:
			done = !w.skipPEM()
		default:
			w.release()
		}
		if done {
			break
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
	switch w.state {
	case maskPEM:
		w.consume(len(w.pending))
	case maskToken:
		// Only a "." that never got its signature can be pending here; it was not part of the token.
		w.emitBytes(w.pending, len(w.pending))
	default:
		// A truncated private-key block is still sensitive, even without its closing delimiter.
		in := pendingView(w.pending)
		if spans := w.scrubber.spans(in, true); len(spans) > 0 {
			w.emit(replaceSpans(in, spans), len(w.pending))
		} else {
			w.emitBytes(w.pending, len(w.pending))
		}
	}
	w.state, w.sigOpen = maskNone, false
	return w.err
}

// release writes the decided part of pending; a secret still open at the tail is replaced now and then suppressed.
func (w *MaskingWriter) release() {
	in := pendingView(w.pending)
	tokens := tokenMatches(in)
	if start := openPEMStart(in); start < len(in) {
		// The tail stays pending for skipPEM: it may hold the first bytes of the END delimiter.
		w.suppress(in, start, max(start, len(in)-pemEndKeep), maskPEM, tokens)
		return
	}
	if start, end, ok := openTokenTail(in, tokens); ok {
		w.sigOpen = strings.HasPrefix(in[start:], signedPrefix) && !strings.Contains(in[start:end], ".")
		w.suppress(in, start, end, maskToken, tokens)
		return
	}
	cut := bytes.LastIndexByte(w.pending, '\n') + 1
	if len(w.pending) >= writerWindow {
		cut = len(w.pending)
	}
	spans := w.scrubber.spansWithTokens(in, false, tokens)
	if cut = w.scrubber.safeCutSpans(in, cut, spans); cut > 0 {
		k := 0
		for k < len(spans) && spans[k].end <= cut {
			k++
		}
		if k == 0 {
			w.emitBytes(w.pending[:cut], cut)
		} else {
			w.emit(replaceSpans(in[:cut], spans[:k]), cut)
		}
	}
}

// suppress masks in[:end] with the open secret at in[start:end] as one more span, then enters state.
func (w *MaskingWriter) suppress(in string, start, end int, state maskState, tokens [][]int) {
	spans := mergeSpans(append(w.scrubber.spansWithTokens(in[:end], false, tokens), matchSpan{start, end}))
	w.emit(replaceSpans(in[:end], spans), end)
	if w.err == nil {
		w.state = state
	}
}

// skipToken drops token bytes and reports whether the token ended with input left to release.
func (w *MaskingWriter) skipToken() bool {
	i := 0
	for ; i < len(w.pending); i++ {
		c := w.pending[i]
		if isTokenByte(c) {
			continue
		}
		if c != '.' || !w.sigOpen {
			break
		}
		if i+1 == len(w.pending) {
			// The next write decides whether this "." starts the signature or ends a sentence.
			w.consume(i)
			return false
		}
		if !isTokenByte(w.pending[i+1]) {
			break
		}
		w.sigOpen = false
	}
	ended := i < len(w.pending)
	w.consume(i)
	if ended {
		w.state, w.sigOpen = maskNone, false
	}
	return ended
}

// skipPEM drops the key body up to its END delimiter and reports whether the block ended.
func (w *MaskingWriter) skipPEM() bool {
	if end := pemEndPattern.FindIndex(w.pending); end != nil {
		w.consume(end[1])
		w.state = maskNone
		return true
	}
	w.consume(max(0, len(w.pending)-pemEndKeep))
	return false
}

func isTokenByte(c byte) bool {
	return c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// openTokenTail finds a token that reaches the end of in, or a session token stopped at a trailing ".".
func openTokenTail(in string, pairs [][]int) (start, end int, ok bool) {
	if len(pairs) == 0 {
		return 0, 0, false
	}
	start, end = pairs[len(pairs)-1][0], pairs[len(pairs)-1][1]
	if end == len(in) {
		return start, end, true
	}
	undecided := end == len(in)-1 && in[end] == '.' && strings.HasPrefix(in[start:], signedPrefix)
	return start, end, undecided && !strings.Contains(in[start:end], ".")
}

// pendingView aliases w.pending only during read-only scans under w.mu before consume mutates the slice.
func pendingView(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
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
	w.consume(consumed)
}

func (w *MaskingWriter) emitBytes(raw []byte, consumed int) {
	if len(raw) > 0 {
		n, err := w.dst.Write(raw)
		if err == nil && n != len(raw) {
			err = io.ErrShortWrite
		}
		if err != nil {
			w.err = err
			return
		}
	}
	w.consume(consumed)
}

func (w *MaskingWriter) consume(consumed int) {
	remaining := copy(w.pending, w.pending[consumed:])
	clear(w.pending[remaining:])
	w.pending = w.pending[:remaining]
	if remaining == 0 && cap(w.pending) > 4*writerWindow {
		w.pending = nil
	}
}

// safeCutSpans pulls cut back before anything that the next write could still turn into a secret.
func (s *Scrubber) safeCutSpans(in string, cut int, spans []matchSpan) int {
	cut = min(cut, suffixPrefixStart(in, pemBeginMarker))
	for _, prefix := range tokenPrefixes {
		cut = min(cut, suffixPrefixStart(in, prefix))
	}
	for _, value := range s.values {
		cut = min(cut, suffixPrefixStart(in, value))
	}
	cut = min(cut, unfinishedHeaderStart(in))
	for _, span := range spans {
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
	if !strings.Contains(in, pemBeginMarker) {
		return len(in)
	}
	start := strings.LastIndex(in, pemBeginMarker)
	if start < 0 {
		return len(in)
	}
	tail := in[start+len(pemBeginMarker):]
	if len(tail) > maxPEMLabel+len(" PRIVATE KEY-----") {
		return len(in)
	}
	if !strings.ContainsAny(tail, "\r\n") && !strings.Contains(tail, "-----") {
		return start
	}
	return len(in)
}

func openPEMStart(in string) int {
	if !strings.Contains(in, pemBeginMarker) {
		return len(in)
	}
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
