package fsx

import (
	"bytes"
	"io"
	"os"
)

// Tail reads at most limit trailing bytes of a file as whole lines: a first line the window cuts is dropped, one
// that starts exactly at the window is kept. An unreadable file reads as "".
func Tail(path string, limit int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || info.Size() <= 0 || limit <= 0 {
		return ""
	}
	// One byte before the window tells whether the window starts on a line boundary.
	start := max(0, info.Size()-limit-1)
	// Bounded by the size just read, so a file growing under the read still returns at most limit bytes.
	size := info.Size() - start
	var buf []byte
	if size > (1<<20)+1 {
		// Grow unusually large windows incrementally rather than trusting a potentially stale file size.
		buf, err = io.ReadAll(io.NewSectionReader(f, start, size))
	} else {
		buf = make([]byte, size)
		var n int
		n, err = f.ReadAt(buf, start)
		buf = buf[:n]
	}
	if err != nil && err != io.EOF {
		return ""
	}
	if info.Size() > limit {
		// Without a newline the whole window is the middle of one line, so Cut's nil suffix is correct.
		_, buf, _ = bytes.Cut(buf, []byte{'\n'})
	}
	return string(buf)
}
