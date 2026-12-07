package plan

import (
	"fmt"
	"os"
	"path/filepath"
)

// Outstanding is one active plan that still has open tasks; Next is its first open task line.
type Outstanding struct {
	Path string `json:"path"`
	Open int    `json:"open"`
	Done int    `json:"done"`
	Next string `json:"next,omitempty"`
}

// Backlog lists the top-level plans in plansDir with an open checkbox, in name order, which is date order.
func Backlog(plansDir string) ([]Outstanding, error) {
	entries, err := os.ReadDir(plansDir)
	if err != nil {
		return nil, fmt.Errorf("read plans dir: %w", err)
	}
	var out []Outstanding
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == "README.md" || filepath.Ext(name) != ".md" {
			continue
		}
		path := filepath.Join(plansDir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			return out, err
		}
		row := Outstanding{Path: path}
		eachCheckbox(string(raw), func(ticked bool, line string) {
			if ticked {
				row.Done++
				return
			}
			row.Open++
			if row.Next == "" {
				row.Next = line
			}
		})
		if row.Open > 0 {
			out = append(out, row)
		}
	}
	return out, nil
}
