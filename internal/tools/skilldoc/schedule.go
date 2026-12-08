package skilldoc

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Schedule is a declarative trigger/schedule hint on SKILL.md frontmatter; accepts a scalar hint or a structured map.
type Schedule struct {
	When     string     `json:"when,omitempty" yaml:"when,omitempty"`
	After    StringList `json:"after,omitempty" yaml:"after,omitempty"`
	Cron     string     `json:"cron,omitempty" yaml:"cron,omitempty"`
	Events   StringList `json:"events,omitempty" yaml:"events,omitempty"`
	Paths    StringList `json:"paths,omitempty" yaml:"paths,omitempty"`
	Priority int        `json:"priority,omitempty" yaml:"priority,omitempty"`
	present  bool
}

// IsZero reports an absent schedule declaration.
func (s Schedule) IsZero() bool {
	return !s.present && s.When == "" && len(s.After) == 0 && s.Cron == "" &&
		len(s.Events) == 0 && len(s.Paths) == 0 && s.Priority == 0
}

// Summary returns a concise single-line description of when the skill should be scheduled.
func (s Schedule) Summary() string {
	var parts []string
	if w := strings.TrimSpace(s.When); w != "" {
		parts = append(parts, w)
	}
	if len(s.After) > 0 {
		parts = append(parts, "after="+strings.Join(s.After, ","))
	}
	if c := strings.TrimSpace(s.Cron); c != "" {
		parts = append(parts, "cron="+c)
	}
	if len(s.Events) > 0 {
		parts = append(parts, "events="+strings.Join(s.Events, ","))
	}
	if len(s.Paths) > 0 {
		parts = append(parts, "paths="+strings.Join(s.Paths, ","))
	}
	return strings.Join(parts, " | ")
}

// UnmarshalYAML accepts a scalar ("After execute completes") or a mapping of Schedule fields.
func (s *Schedule) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		s.When = strings.TrimSpace(n.Value)
		s.present = s.When != ""
		return nil
	case yaml.MappingNode:
		type rawSchedule struct {
			When     string     `yaml:"when"`
			After    StringList `yaml:"after"`
			Cron     string     `yaml:"cron"`
			Events   StringList `yaml:"events"`
			Paths    StringList `yaml:"paths"`
			Priority int        `yaml:"priority"`
		}
		var raw rawSchedule
		if err := n.Decode(&raw); err != nil {
			return err
		}
		s.When = strings.TrimSpace(raw.When)
		s.After = raw.After
		s.Cron = strings.TrimSpace(raw.Cron)
		s.Events = raw.Events
		s.Paths = raw.Paths
		s.Priority = raw.Priority
		s.present = true
		return nil
	default:
		return fmt.Errorf("schedule must be a string or a mapping")
	}
}

// ScheduledSkill is one skill directory whose SKILL.md declares a schedule/trigger hint.
type ScheduledSkill struct {
	Name        string   `json:"name"`
	Dir         string   `json:"dir"`
	Kind        Kind     `json:"kind"`
	Description string   `json:"description,omitempty"`
	Schedule    Schedule `json:"schedule"`
}

// DiscoverScheduled scans skill roots for SKILL.md files carrying a non-empty schedule field, highest priority first.
func DiscoverScheduled(roots ...string) ([]ScheduledSkill, []Finding) {
	var out []ScheduledSkill
	var findings []Finding
	seen := map[string]bool{}
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			dir := filepath.Join(root, e.Name())
			if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
				continue
			}
			doc, err := ParseDir(dir)
			if err != nil {
				findings = append(findings, Finding{Path: dir, Rule: "schedule", Level: LevelMedium, Msg: err.Error()})
				continue
			}
			if doc.Front.Schedule.IsZero() || seen[doc.Name] {
				continue
			}
			seen[doc.Name] = true
			findings = append(findings, doc.Problems...)
			out = append(out, ScheduledSkill{
				Name: doc.Name, Dir: doc.Dir, Kind: doc.Kind,
				Description: doc.Front.Description, Schedule: doc.Front.Schedule,
			})
		}
	}
	slices.SortFunc(out, func(a, b ScheduledSkill) int {
		if a.Schedule.Priority != b.Schedule.Priority {
			return b.Schedule.Priority - a.Schedule.Priority
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, findings
}
