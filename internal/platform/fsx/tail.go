package fsx

import (
	"io"
	"os"
	"strings"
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
	if err != nil {
		return ""
	}
	offset := max(0, info.Size()-limit)
	if offset == 0 {
		// Bounded by the size just read, so a file growing under the read still returns at most limit bytes.
		buf, err := io.ReadAll(io.NewSectionReader(f, 0, info.Size()))
		if err != nil {
			return ""
		}
		return string(buf)
	}
	// One byte before the window tells whether the window starts on a line boundary.
	buf, err := io.ReadAll(io.NewSectionReader(f, offset-1, info.Size()-offset+1))
	if err != nil || len(buf) == 0 {
		return ""
	}
	text := string(buf[1:])
	if buf[0] == '\n' {
		return text
	}
	_, rest, found := strings.Cut(text, "\n")
	if !found {
		return "" // the whole window is the middle of one line
	}
	return rest
}
