package statusline

import (
	"math"
	"os"
	"strconv"
	"strings"
)

// rgb is one colour with int channels so mixing math never wraps.
type rgb [3]int

// sgrReset resets styling; userGreen is the PS1 bold green for the user name.
const (
	sgrReset  = "\x1b[0m"
	userGreen = "\x1b[01;32m"
)

// colorMode picks the escape form: truecolor when COLORTERM advertises it, else the xterm 256 palette.
type colorMode int

const (
	mode256 colorMode = iota
	modeTrue
)

func detectMode() colorMode {
	ct := strings.ToLower(os.Getenv("COLORTERM"))
	if strings.Contains(ct, "truecolor") || strings.Contains(ct, "24bit") {
		return modeTrue
	}
	return mode256
}

// gemini is the default ramp of the old gradient statusline, first stop leftmost.
var gemini = []rgb{{0x47, 0x96, 0xE4}, {0x84, 0x7A, 0xCE}, {0xC3, 0x67, 0x7F}, {0xFF, 0x6B, 0x9D}}

// Semantic tones of the old default palette.
var (
	toneAdd   = rgb{0x1F, 0x9D, 0x57}
	toneDel   = rgb{0xD6, 0x3A, 0x3A}
	toneDim   = rgb{0x8A, 0x7E, 0x90}
	tonePunct = rgb{0x6B, 0x6B, 0x78}
)

func mix(a, b rgb, w float64) rgb {
	var out rgb
	for i := range out {
		out[i] = int(math.Round(float64(a[i]) + (float64(b[i])-float64(a[i]))*w))
	}
	return out
}

func towardWhite(c rgb, w float64) rgb { return mix(c, rgb{255, 255, 255}, w) }

// gradAt samples stops at frac in [0,1] with smoothstep easing inside each span.
func gradAt(stops []rgb, frac float64) rgb {
	switch len(stops) {
	case 0:
		return rgb{150, 150, 160}
	case 1:
		return stops[0]
	}
	t := min(max(frac*100, 0), 100)
	step := 100 / float64(len(stops)-1)
	k := min(int(t/step), len(stops)-2)
	x := min(max((t-float64(k)*step)/step, 0), 1)
	return mix(stops[k], stops[k+1], x*x*(3-2*x))
}

// bright scales c until its strongest channel is 255: same hue, full brightness.
func bright(c rgb) rgb {
	top := max(c[0], c[1], c[2])
	if top == 0 {
		return c
	}
	for i, v := range c {
		c[i] = (v*255 + top/2) / top
	}
	return c
}

// to256 maps c to the nearest xterm-256 index: the gray ramp for near-grays, else the 6x6x6 cube.
func to256(c rgb) int {
	r, g, b := c[0], c[1], c[2]
	if absInt(r-g) < 10 && absInt(g-b) < 10 {
		switch {
		case r < 8:
			return 16
		case r > 248:
			return 231
		}
		return 232 + min(int(math.Round(float64(r-8)/10)), 23)
	}
	q := func(v int) int {
		switch {
		case v < 48:
			return 0
		case v < 115:
			return 1
		}
		return (v - 35) / 40
	}
	return 16 + 36*q(r) + 6*q(g) + q(b)
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// appendTransition appends the SGR transition from prev to (c, bold), coalescing identical runs.
func appendTransition(dst []byte, mode colorMode, c rgb, bold bool, prev *spanStyle) []byte {
	code := 0
	if mode == mode256 {
		code = to256(c)
		if prev.set && prev.bold == bold && prev.code == code {
			return dst
		}
	} else if prev.set && prev.bold == bold && prev.rgb == c {
		return dst
	}
	dst = append(dst, "\x1b["...)
	if bold && (!prev.set || !prev.bold) {
		dst = append(dst, "1;"...)
	} else if !bold && prev.set && prev.bold {
		dst = append(dst, "22;"...)
	}
	if mode == modeTrue {
		dst = append(dst, "38;2;"...)
		dst = strconv.AppendInt(dst, int64(c[0]), 10)
		dst = append(dst, ';')
		dst = strconv.AppendInt(dst, int64(c[1]), 10)
		dst = append(dst, ';')
		dst = strconv.AppendInt(dst, int64(c[2]), 10)
	} else {
		dst = append(dst, "38;5;"...)
		dst = strconv.AppendInt(dst, int64(code), 10)
	}
	*prev = spanStyle{rgb: c, code: code, bold: bold, set: true}
	return append(dst, 'm')
}

type spanStyle struct {
	rgb  rgb
	code int
	bold bool
	set  bool
}

func paint(mode colorMode, c rgb, s string, bold bool) string {
	var st spanStyle
	b := appendTransition(make([]byte, 0, len(s)+24), mode, c, bold, &st)
	b = append(b, s...)
	return string(append(b, sgrReset...))
}
