package hook

import "strconv"

// Env is the LANE_* environment contract handed to every hook.
type Env struct {
	Name, Path, Branch, Base, Agent, Target, Commit, Root string
	Port                                                  int
	Extra                                                 map[string]string
}

// Environ returns a fresh copy of base plus the LANE_* variables and Extra; base is never mutated.
func (e Env) Environ(base []string) []string {
	out := make([]string, 0, len(base)+9+len(e.Extra))
	out = append(out, base...)
	out = append(out,
		"LANE_NAME="+e.Name,
		"LANE_PATH="+e.Path,
		"LANE_BRANCH="+e.Branch,
		"LANE_BASE="+e.Base,
		"LANE_AGENT="+e.Agent,
		"LANE_PORT="+strconv.Itoa(e.Port),
		"LANE_TARGET="+e.Target,
		"LANE_COMMIT="+e.Commit,
		"LANE_ROOT="+e.Root,
	)
	for k, v := range e.Extra {
		out = append(out, k+"="+v)
	}
	return out
}
