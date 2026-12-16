package meter

import "time"

// Context is context-window use: the size of the newest prompt against the window, distinct from summed spend.
type Context struct {
	Model        string    `json:"model"`
	WindowTokens int64     `json:"window"`
	UsedTokens   int64     `json:"used"`
	OutputTokens int64     `json:"output,omitempty"`
	Pct          float64   `json:"pct"`
	UpdatedAt    time.Time `json:"at"`
}

// ComputePct returns UsedTokens × 100 / WindowTokens clamped to [0, 100]; 0 when the window is unknown.
func (c Context) ComputePct() float64 {
	if c.WindowTokens <= 0 || c.UsedTokens <= 0 {
		return 0
	}
	return min(float64(c.UsedTokens)*100/float64(c.WindowTokens), 100)
}
