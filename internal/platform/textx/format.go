package textx

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"
)

const ellipsis = "…"

var byteUnits = [...]string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}

// Truncate caps s at maxRunes runes, the last being "…" when anything was cut; maxRunes <= 0 yields "".
func Truncate(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if len(s) <= maxRunes {
		return s
	}
	kept, cut := 0, 0
	for i := range s {
		if kept == maxRunes-1 {
			cut = i
		} else if kept == maxRunes {
			return s[:cut] + ellipsis
		}
		kept++
	}
	return s
}

// ShortHome replaces a leading home directory with "~"; only whole path components match, so /home/al != /home/alice.
func ShortHome(path, home string) string {
	home = strings.TrimRight(home, string(filepath.Separator))
	if home == "" {
		return path
	}
	if path == home {
		return "~"
	}
	if len(path) > len(home) && path[len(home)] == filepath.Separator && strings.HasPrefix(path, home) {
		return "~" + path[len(home):]
	}
	return path
}

// ValidSlug reports whether s matches ^[a-z0-9]+(-[a-z0-9]+)*$ without compiling a regexp.
func ValidSlug(s string) bool {
	if s == "" || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	prevDash := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '-':
			if prevDash {
				return false
			}
			prevDash = true
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			prevDash = false
		default:
			return false
		}
	}
	return true
}

// ShortHash is the first n hex digits of SHA-256(data); n outside 1..63 returns the full 64-digit digest.
func ShortHash(data []byte, n int) string {
	sum := sha256.Sum256(data)
	if n <= 0 || n >= 64 {
		return hex.EncodeToString(sum[:])
	}
	return hex.EncodeToString(sum[:(n+1)/2])[:n]
}

// FormatByteCount renders exact counts below 1 KiB ("1 byte", "42 bytes") and IEC units with one decimal above.
func FormatByteCount(n int) string {
	if n == 1 {
		return "1 byte"
	}
	return formatByteCount(n)
}

// Keep the constant singular case free of the allocating formatter's stack frame.
func formatByteCount(n int) string {
	if n < 1024 {
		var buf [24]byte
		return string(append(strconv.AppendInt(buf[:0], int64(n), 10), " bytes"...))
	}
	v := float64(n) / 1024
	i := 0
	for v >= 1024 && i < len(byteUnits)-1 {
		v /= 1024
		i++
	}
	var buf [32]byte
	out := strconv.AppendFloat(buf[:0], v, 'f', 1, 64)
	out = append(out, ' ')
	return string(append(out, byteUnits[i]...))
}
