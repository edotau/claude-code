package meter

import "time"

// Context is context-window use: the size of the newest prompt against the window, distinct from summed spend.
type Context struct {
	Model        string    `json:"model"`
	WindowTokens int64     `json:"window"`           // tokens the model was launched at; 0 = unknown
	UsedTokens   int64     `json:"used"`             // input + cache read + cache write of the newest call, plus output
	OutputTokens int64     `json:"output,omitempty"` // the output share of UsedTokens
	Pct          float64   `json:"pct"`              // UsedTokens as a percentage of WindowTokens
	UpdatedAt    time.Time `json:"at"`
}

// ComputePct returns UsedTokens × 100 / WindowTokens clamped to [0, 100]; 0 when the window is unknown.
func (c Context) ComputePct() float64 {
	if c.WindowTokens <= 0 || c.UsedTokens <= 0 {
		return 0
	}
	return min(float64(c.UsedTokens)*100/float64(c.WindowTokens), 100)
}
