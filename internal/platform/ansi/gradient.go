package ansi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// RGB is one 24-bit colour.
type RGB [3]uint8

// Depth is how many colours the terminal takes; DepthBasic keeps the 16-colour Palette styles and paints no ramp.
type Depth int

const (
	DepthBasic Depth = iota
	Depth256
	DepthTrue
)

// DefaultGradient is the ramp used when theme/statusline.json names none or names an unknown one.
const DefaultGradient = "gemini"

// gradients are the named ramps as 0xRRGGBB stops, first stop leftmost.
var gradients = map[string][]uint32{
	"gemini":           {0x4796E4, 0x847ACE, 0xC3677F, 0xFF6B9D},
	"gemini-plum":      {0x7FA6E0, 0xC89BD8, 0xCE7A93, 0xE06B93},
	"tokyonight":       {0x7AA2F7, 0xBB9AF7, 0xFF6B9D},
	"shades-of-purple": {0x4D21FC, 0x847ACE, 0xFF6B9D},
	"dracula":          {0x8BE9FD, 0xBD93F9, 0xFF79C6, 0xFF6B9D},
	"ayu-dark":         {0x39BAE6, 0xFFB454, 0xFF6B9D},
	"github-dark":      {0x79B8FF, 0xB392F0, 0xFF6B9D},
	"atom-one-dark":    {0x61AEEE, 0xC678DD, 0xE06C75},
	"nord":             {0x88C0D0, 0x81A1C1, 0x5E81AC, 0xB48EAD},
	"rose-pine":        {0x9CCFD8, 0xC4A7E7, 0xEB6F92},
	"aurora":           {0x3AA6FF, 0x46D9B5, 0xFFD166, 0xFF6B9D},
	"ocean":            {0x2EC5CE, 0x3A86FF, 0x5E60CE, 0x7400B8},
	"sunset":           {0xFFB454, 0xFF7A5C, 0xE5446D, 0x9D4EDD},
	"minimal":          {0x9CC09F, 0xEED49F, 0xF5A97F, 0x8AADF4, 0xE89B9E, 0xA6DA95},
}

// GradientNames lists every named ramp, sorted.
func GradientNames() []string {
	names := make([]string, 0, len(gradients))
	for name := range gradients {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// GradientStops returns the stops of a named ramp; ok is false for an unknown name.
func GradientStops(name string) ([]RGB, bool) {
	hexes, ok := gradients[name]
	if !ok {
		return nil, false
	}
	stops := make([]RGB, len(hexes))
	for i, h := range hexes {
		stops[i] = RGB{uint8(h >> 16), uint8(h >> 8), uint8(h)}
	}
	return stops, true
}

// configuredGradient reads "gradient" from <config dir>/theme/statusline.json once per process.
var configuredGradient = sync.OnceValue(func() []RGB {
	var cfg struct {
		Gradient string `json:"gradient"`
	}
	if dir := ansiConfigDir(); dir != "" {
		if raw, err := os.ReadFile(filepath.Join(dir, "theme", "statusline.json")); err == nil {
			_ = json.Unmarshal(raw, &cfg) // an unreadable file falls back to the default ramp
		}
	}
	if stops, ok := GradientStops(cfg.Gradient); ok {
		return stops
	}
	stops, _ := GradientStops(DefaultGradient)
	return stops
})

func ansiConfigDir() string {
	if env := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// DetectDepth reads COLORTERM and TERM; a terminal that names neither capability gets the basic palette.
func DetectDepth() Depth {
	colorterm, term := os.Getenv("COLORTERM"), os.Getenv("TERM")
	switch {
	case colorterm == "truecolor" || colorterm == "24bit" || strings.Contains(term, "direct"):
		return DepthTrue
	case strings.Contains(term, "256color"):
		return Depth256
	}
	return DepthBasic
}

// GradAt samples stops at frac in [0,1], linear between neighbours; no stops is black, one stop is flat.
func GradAt(stops []RGB, frac float64) RGB {
	if len(stops) == 0 {
		return RGB{}
	}
	frac = min(max(frac, 0), 1)
	pos := frac * float64(len(stops)-1)
	i := min(int(pos), len(stops)-1)
	j := min(i+1, len(stops)-1)
	w := pos - float64(i)
	var out RGB
	for c := range out {
		out[c] = uint8(float64(stops[i][c])*(1-w) + float64(stops[j][c])*w + 0.5)
	}
	return out
}

// fg builds the foreground Style for rgb at depth; DepthBasic has no such style and returns "".
func fg(depth Depth, rgb RGB, bold bool) Style {
	prefix := ""
	if bold {
		prefix = "1;"
	}
	switch depth {
	case DepthTrue:
		return Style(prefix + "38;2;" + strconv.Itoa(int(rgb[0])) + ";" + strconv.Itoa(int(rgb[1])) + ";" + strconv.Itoa(int(rgb[2])))
	case Depth256:
		return Style(prefix + "38;5;" + strconv.Itoa(to256(rgb)))
	}
	return ""
}

// xterm 256 palette: 16 is the cube's black and 231 its white; 232..255 is a gray ramp from level 8 in steps of 10.
const (
	cubeBase, cubeWhite = 16, 231
	grayBase, grayFirst = 232, 8
	grayLast, graySteps = 248, 24
)

// to256 maps rgb to the xterm 256 palette: the gray ramp for grays, else the 6x6x6 cube.
func to256(rgb RGB) int {
	r, g, b := int(rgb[0]), int(rgb[1]), int(rgb[2])
	if r != g || g != b {
		return cubeBase + 36*cubeStep(r) + 6*cubeStep(g) + cubeStep(b)
	}
	switch {
	case r < grayFirst:
		return cubeBase
	case r > grayLast:
		return cubeWhite
	}
	return grayBase + (r-grayFirst)*graySteps/(grayLast-grayFirst+1)
}

// cubeLevels are the six channel values of the colour cube.
var cubeLevels = [...]int{0, 95, 135, 175, 215, 255}

// cubeStep is the index of the cube level nearest v.
func cubeStep(v int) int {
	best := 0
	for i, level := range cubeLevels {
		if abs(v-level) < abs(v-cubeLevels[best]) {
			best = i
		}
	}
	return best
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func (t Theme) hasGradient() bool { return t.Enabled && t.Depth != DepthBasic && len(t.Stops) > 0 }

// Pin narrows the ramp to its one colour at frac, so Cyan and At then paint that colour.
func (t Theme) Pin(frac float64) Theme {
	if t.hasGradient() {
		t.Stops = []RGB{GradAt(t.Stops, frac)}
	}
	return t
}

// At paints s bold in the ramp colour at frac; without a ramp it falls back to the Cyan role.
func (t Theme) At(frac float64, s string) string {
	if !t.hasGradient() {
		return t.Paint(t.Palette.Cyan, s)
	}
	return t.Paint(fg(t.Depth, GradAt(t.Stops, frac), true), s)
}

// Sweep paints s rune by rune across the whole ramp, bold; without a ramp it falls back to the Heading style.
func (t Theme) Sweep(s string) string {
	if !t.hasGradient() {
		return t.Paint(t.Palette.Heading, s)
	}
	runes := []rune(s)
	last := float64(max(len(runes)-1, 1))
	var b strings.Builder
	for i, r := range runes {
		if r == ' ' {
			b.WriteRune(r)
			continue
		}
		b.WriteString(t.Paint(fg(t.Depth, GradAt(t.Stops, float64(i)/last), true), string(r)))
	}
	return b.String()
}
