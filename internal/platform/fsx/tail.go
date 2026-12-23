package fsx

import (
	"bytes"
	"errors"
	"io"
	"os"
	"unsafe"
)

// Tail reads up to limit trailing bytes as whole lines, dropping a line the window cuts; unreadable reads as "".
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
	start := max(0, info.Size()-limit-1)
	size := info.Size() - start
	var buf []byte
	if size > (1<<20)+1 {
		buf, err = io.ReadAll(io.NewSectionReader(f, start, size))
	} else {
		buf = make([]byte, size)
		var n int
		n, err = f.ReadAt(buf, start)
		buf = buf[:n]
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	held := cap(buf)
	if info.Size() > limit {
		_, buf, _ = bytes.Cut(buf, []byte{'\n'})
	}
	if len(buf) == 0 {
		return ""
	}
	if len(buf) < held/2 {
		return string(buf)
	}
	return unsafe.String(&buf[0], len(buf))
}
