package plan

import "os"

// Outstanding is one active plan that still has open tasks; Next is its first open task line.
type Outstanding struct {
	Path string `json:"path"`
	Open int    `json:"open"`
	Done int    `json:"done"`
	Next string `json:"next,omitempty"`
	// Problem is why `plan ready` and `plan tick` cannot read the plan; its boxes are then edited by hand.
	Problem string `json:"problem,omitempty"`
}

// Backlog lists the top-level plans in plansDir with an open checkbox, in name order, which is date order.
func Backlog(plansDir string) ([]Outstanding, error) {
	files, err := planFiles(plansDir)
	if err != nil {
		return nil, err
	}
	var out []Outstanding
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			return out, err
		}
		row := Outstanding{Path: path}
		if row.Open, row.Done, row.Next = tally(string(raw)); row.Open == 0 {
			continue
		}
		if _, err := Parse(path, raw); err != nil {
			row.Problem = err.Error()
		}
		out = append(out, row)
	}
	return out, nil
}
