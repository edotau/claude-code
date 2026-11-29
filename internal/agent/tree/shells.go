// shells.go reads a session transcript's background Bash tasks: launch, task id and the closing task notification.

package tree

import (
	"bytes"
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"time"

	"github.com/edotau/claude-code/internal/platform/textutil"
)

const (
	shellUnknown  = "unknown" // no notification and the session is not live: the exit was never recorded
	shellCmdMax   = 1000
	shellDescMax  = 200
	bashRecentMax = 256 // foreground Bash calls kept so a late-backgrounded one can still be bound
	bashRecentCmd = 500
)

// bashUse is a foreground Bash tool_use kept until its result shows whether it moved to the background.
type bashUse struct {
	desc, cmd string
	at        time.Time
}

// bashRec is a bashUse as cached, so a result in a later scan can still bind it.
type bashRec struct {
	ID   string    `json:"id"`
	Desc string    `json:"desc,omitempty"`
	Cmd  string    `json:"cmd,omitempty"`
	At   time.Time `json:"at"`
}

// Shell is one background Bash task of a session; Status is running|completed|failed|killed|unknown.
type Shell struct {
	ID          string    `json:"id"`
	Description string    `json:"description"`
	Command     string    `json:"command"`
	Status      string    `json:"status"`
	Started     time.Time `json:"started"`
	Ended       time.Time `json:"ended,omitzero"`
	Output      string    `json:"output"` // the task's output file; it may be gone once the session ends
}

// shellRec is one launch as cached: TU joins the tool_use to its result, which names the task id.
type shellRec struct {
	TU      string    `json:"tu"`
	ID      string    `json:"id,omitempty"`
	Desc    string    `json:"desc,omitempty"`
	Cmd     string    `json:"cmd,omitempty"`
	Started time.Time `json:"started"`
	Status  string    `json:"status,omitempty"` // from the task notification; "" while no notification was seen
	Ended   time.Time `json:"ended,omitzero"`
	Out     string    `json:"out,omitempty"`
}

var shellMarkers = [][]byte{
	[]byte(`"name":"Bash"`), []byte(`"run_in_background"`), []byte(`"backgroundTaskId"`), []byte(`<task-notification>`), []byte(`.output`),
}

var (
	notificationRe = regexp.MustCompile(`<task-notification>(.*?)</task-notification>`)
	noteTaskRe     = regexp.MustCompile(`<task-id>([^<]+)</task-id>`)
	noteStatusRe   = regexp.MustCompile(`<status>([^<]+)</status>`)
	noteOutputRe   = regexp.MustCompile(`<output-file>([^<]+)</output-file>`)
)

// shellLine is the record subset the shell scan reads; toolUseResult is a string or an object.
type shellLine struct {
	Type          string          `json:"type"`
	Timestamp     string          `json:"timestamp"`
	ToolUseResult json.RawMessage `json:"toolUseResult"`
	Message       struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type shellBlock struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	ID        string `json:"id"`
	ToolUseID string `json:"tool_use_id"`
	Input     struct {
		Description string `json:"description"`
		Command     string `json:"command"`
		Background  bool   `json:"run_in_background"`
	} `json:"input"`
}

// addMain folds one main-transcript line into the entry's shells; lines without a marker cost one byte search each.
func (f *folder) addMain(line []byte) {
	hit := false
	for _, m := range shellMarkers {
		if bytes.Contains(line, m) {
			hit = true
			break
		}
	}
	var rec shellLine
	if !hit || json.Unmarshal(line, &rec) != nil {
		return
	}
	at := parseRFC3339(rec.Timestamp)
	switch rec.Type {
	case "assistant":
		f.addLaunches(rec, at)
	case "user":
		f.addTaskID(rec)
		f.addNotifications(line, at)
	case "queue-operation", "attachment":
		f.addNotifications(line, at)
	}
}

func (f *folder) addLaunches(rec shellLine, at time.Time) {
	var blocks []shellBlock
	if json.Unmarshal(rec.Message.Content, &blocks) != nil {
		return
	}
	for _, b := range blocks {
		if b.Type != "tool_use" || b.Name != "Bash" {
			continue
		}
		desc := textutil.CapRunes(textutil.OneLine(b.Input.Description), shellDescMax, "…")
		if b.Input.Background {
			f.e.Shells = append(f.e.Shells, shellRec{
				TU: b.ID, Started: at, Desc: desc,
				Cmd: textutil.CapRunes(textutil.RedactSecrets(b.Input.Command), shellCmdMax, "…"),
			})
			continue
		}
		f.rememberBash(b.ID, bashUse{desc: desc, at: at,
			cmd: textutil.CapRunes(textutil.RedactSecrets(b.Input.Command), bashRecentCmd, "…")})
	}
}

// rememberBash keeps the newest bashRecentMax foreground calls, evicting the oldest.
func (f *folder) rememberBash(id string, u bashUse) {
	if f.bash == nil {
		f.bash = map[string]bashUse{}
	}
	f.bash[id] = u
	f.bashOrder = append(f.bashOrder, id)
	if len(f.bashOrder) > bashRecentMax {
		delete(f.bash, f.bashOrder[0])
		f.bashOrder = f.bashOrder[1:]
	}
}

// saveBash writes the still-unbound foreground calls, oldest first, back to the entry.
func (f *folder) saveBash() {
	f.e.Bash = nil
	done := map[string]bool{}
	for _, id := range f.bashOrder {
		if u, ok := f.bash[id]; ok && !done[id] {
			done[id] = true
			f.e.Bash = append(f.e.Bash, bashRec{ID: id, Desc: u.desc, Cmd: u.cmd, At: u.at})
		}
	}
}

// addTaskID binds a launch to its task id and records the output dir an Agent result shows.
func (f *folder) addTaskID(rec shellLine) {
	var res struct {
		TaskID     string `json:"backgroundTaskId"`
		OutputFile string `json:"outputFile"`
	}
	if json.Unmarshal(rec.ToolUseResult, &res) != nil {
		return
	}
	if res.OutputFile != "" {
		f.e.TaskDir = filepath.Dir(res.OutputFile)
	}
	var blocks []shellBlock
	if res.TaskID == "" || json.Unmarshal(rec.Message.Content, &blocks) != nil {
		return
	}
	for _, b := range blocks {
		if b.ToolUseID != "" && !f.bindTask(b.ToolUseID, res.TaskID) {
			f.lateShell(b.ToolUseID, res.TaskID)
		}
	}
}

// bindTask names the task id of the explicit launch tu; false when tu launched none.
func (f *folder) bindTask(tu, id string) bool {
	for i := range f.e.Shells {
		if r := &f.e.Shells[i]; r.TU == tu {
			r.ID = cmp.Or(r.ID, id)
			return true
		}
	}
	return false
}

// lateShell records a foreground Bash call that was moved to the background: its result carries the task id.
func (f *folder) lateShell(tu, id string) {
	u, ok := f.bash[tu]
	if !ok {
		return
	}
	f.e.Shells = append(f.e.Shells, shellRec{TU: tu, ID: id, Desc: u.desc, Started: u.at,
		Cmd: textutil.CapRunes(u.cmd, shellCmdMax, "…")})
	delete(f.bash, tu)
}

// addNotifications closes the shells named by the line's task-notification blocks; the first notification wins.
func (f *folder) addNotifications(line []byte, at time.Time) {
	for _, m := range notificationRe.FindAllSubmatch(line, -1) {
		id, status, out := submatch(noteTaskRe, m[1]), submatch(noteStatusRe, m[1]), submatch(noteOutputRe, m[1])
		if out != "" {
			f.e.TaskDir = filepath.Dir(out)
		}
		for i := range f.e.Shells {
			if r := &f.e.Shells[i]; id != "" && r.ID == id && r.Status == "" {
				r.Status, r.Ended, r.Out = status, at, out
			}
		}
	}
}

func submatch(re *regexp.Regexp, b []byte) string {
	if m := re.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}

// shells lists the entry's bound launches; an open one reads running until settleShells.
func (e *scanEntry) shells(project, sessionID string) []Shell {
	dir := e.TaskDir
	if dir == "" {
		dir = filepath.Join(taskRoot(), "claude-"+strconv.Itoa(os.Getuid()), project, sessionID, "tasks")
	}
	var out []Shell
	for _, r := range e.Shells {
		if r.ID == "" {
			continue
		}
		s := Shell{ID: r.ID, Description: r.Desc, Command: r.Cmd, Status: r.Status, Started: r.Started, Ended: r.Ended, Output: r.Out}
		if s.Status == "" {
			s.Status = statusRunning
		}
		if s.Output == "" {
			s.Output = filepath.Join(dir, r.ID+".output")
		}
		out = append(out, s)
	}
	return out
}

// taskRoot is where Claude Code keeps task output; macOS resolves /tmp to /private/tmp, not $TMPDIR.
func taskRoot() string {
	if runtime.GOOS == "darwin" {
		return "/private/tmp"
	}
	return os.TempDir()
}

// settleShells marks the shells of a session that is not live and never reported an exit as unknown.
func settleShells(shells []Shell) []Shell {
	for i := range shells {
		if shells[i].Status == statusRunning {
			shells[i].Status = shellUnknown
		}
	}
	return shells
}
