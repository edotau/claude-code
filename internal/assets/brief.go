package assets

import "cmp"

type BriefFrame struct {
	Agent, OwnedLine, Verify, Report, Task, ReportsDir string
	Rtk                                                bool   // the rtk shell-output line shows
	Handback                                           string // "tool", "json" or "": how the return contract is asked
}

var briefTemplates = loadTemplates("brief/*.tmpl")

func renderBriefText(name string, input any) string { return renderFrom(briefTemplates(), name, input) }

// PiHandback is the shared return contract worded for Pi's handback tool, for a prompt no brief rendered.
func PiHandback() string {
	return renderBriefText("brief/handback", tmplFields{"HandbackTool": true, "HandbackBlock": false})
}

func BriefBody(in BriefFrame) string {
	handback := cmp.Or(in.Handback, map[bool]string{true: "tool"}[in.Agent == "pi"])
	return renderBriefText("brief.tmpl", tmplFields{
		"Agent": in.Agent, "OwnedLine": in.OwnedLine, "Verify": in.Verify, "Report": in.Report, "Task": in.Task,
		"ReportsDir": in.ReportsDir, "Rtk": in.Rtk, "Handback": handback, "HandbackTool": handback == "tool", "HandbackBlock": false,
	})
}

func ReviewLoop() string { return string(read("brief/review-loop.txt")) }

func LoopPlanner(goal string, round, limit, maxParts, maxID, digestChars int, digest string) string {
	return renderBriefText("loop-planner.tmpl", tmplFields{
		"Goal": goal, "Round": round, "Max": limit, "MaxParts": maxParts, "MaxID": maxID,
		"DigestChars": digestChars, "Digest": digest,
	})
}

// LensTable is the concept-review lens list: id, title, objective, questions and extra text per lens.
func LensTable() []byte { return read("brief/lenses.json") }

// LensPrompt is the prompt of one concept-review lens.
func LensPrompt(title, objective string, questions []string, extra string) string {
	return renderBriefText("lens.tmpl", tmplFields{"Title": title, "Objective": objective, "Questions": questions, "Extra": extra})
}

func ReviewNeutral() string { return string(read("brief/review-neutral.txt")) }

func ReviewAdversarial(clean string) string {
	return renderBriefText("review-adversarial.tmpl", tmplFields{"Clean": clean})
}

func TakeoverBrief(agentName, cut, task string, partialBytes int, partial string) string {
	return renderBriefText("takeover.tmpl", tmplFields{
		"Agent": agentName, "Cut": cut, "Task": task, "Bytes": partialBytes, "Partial": partial,
	})
}
