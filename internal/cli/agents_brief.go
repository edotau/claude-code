package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/platform/paths"
)

var errBriefUsage = errors.New("brief usage")

// Implementation briefs require both an ownership boundary and a verification criterion.
func cmdAgentsBrief(args []string) int {
	fs := agentsFlags("brief")
	pathMode := fs.Bool("path", false, "reserve a unique empty brief file; optional agent argument")
	taskFile := fs.String("task", "", "the authored task text file; - reads stdin")
	handoff := fs.String("handoff", "", "a typed handoff JSON file whose brief view is added to Context")
	var input agent.BriefInput
	briefInputFlags(fs, &input)
	shape := briefShapeFlags(fs)
	pos, err := helptext.ParseArgs(fs, args)
	if err != nil {
		return helptext.ExitCode(err)
	}
	if shape.id != "" {
		return renderShapeBrief(fs, shape, pos)
	}
	if *pathMode {
		return printBriefPath(fs, pos)
	}
	if err := checkBriefUsage(*taskFile, pos, input); err != nil {
		if errors.Is(err, errBriefUsage) {
			fs.Usage()
			return 2
		}
		return helptext.FailUsage("agents brief: %v", err)
	}
	extra, err := handoffText(*handoff)
	if err != nil {
		return helptext.Fail("agents brief: --handoff: %v", err)
	}
	return renderAgentsBrief(*taskFile, input, extra)
}

// handoffText is the typed handoff file's brief view for the task body; "" without a file.
func handoffText(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var h memory.Handoff
	if err := json.Unmarshal(b, &h); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if err := h.Validate(); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return "Handoff:\n" + h.Brief(memory.HandoffBriefRows), nil
}

func briefInputFlags(fs *flag.FlagSet, input *agent.BriefInput) {
	fs.Func("own", "a file or directory the leaf may edit; repeat per path", func(v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New("owned path cannot be blank")
		}
		input.Owned = append(input.Owned, v)
		return nil
	})
	fs.StringVar(&input.Mode, "mode", "", "brief Mode: header line (default: implementation; edit only owned files)")
	fs.StringVar(&input.Role, "role", "", "role block in the brief: "+strings.Join(agent.RoleIDs(), ", "))
	fs.StringVar(&input.Objective, "objective", "", "one-sentence outcome for the Objective: header")
	fs.StringVar(&input.Context, "context", "", "evidence, files, dependencies, or prior decisions for Context:")
	fs.StringVar(&input.Method, "method", "", "skill or workflow method for the Method: header")
	fs.StringVar(&input.Acceptance, "acceptance", "", "observable acceptance criteria for the Acceptance: header")
	fs.StringVar(&input.Report, "report", "", "where the leaf writes its full report")
	fs.StringVar(&input.Verify, "verify", "", "how to verify completion")
	fs.StringVar(&input.Agent, "agent", "", "agent named in the brief header")
	fs.StringVar(&input.PlanTask, "plan-task", "", "plan task id the brief's Task: line carries")
	fs.StringVar(&input.Tier, "tier", "", "task tier in the brief header: "+strings.Join(agent.TierNames(), "|"))
	fs.Func("codemode", "true|false: the target run's code mode (default: this shell's CODEMODE)", func(v string) error {
		if v != "true" && v != "false" {
			return fmt.Errorf("want true or false, got %q", v)
		}
		on := v == "true"
		input.CodeMode = &on
		return nil
	})
}

func checkBriefUsage(taskFile string, pos []string, input agent.BriefInput) error {
	if input.Role != "" {
		if _, ok := agent.RoleByID(input.Role); !ok {
			return fmt.Errorf("unknown --role %q; known: %s", input.Role, strings.Join(agent.RoleIDs(), ", "))
		}
	}
	if len(pos) > 0 || (taskFile == "" && strings.TrimSpace(input.Objective) == "") {
		return errBriefUsage
	}
	if !input.IsReadOnly() && (len(input.Owned) == 0 || strings.TrimSpace(input.Verify) == "") {
		return errBriefUsage
	}
	return nil
}

// shapeFlags is the typed input of `agents brief --shape`.
type shapeFlags struct {
	id, from      string
	write, schema *bool
	in            agent.SkillRequest
}

func briefShapeFlags(fs *flag.FlagSet) *shapeFlags {
	sf := &shapeFlags{write: fs.Bool("write", false, "with --shape: create the files under the config dir, never overwriting"),
		schema: fs.Bool("synthesis-schema", false, "with --shape skill: print an example synthesis record to fill")}
	fs.StringVar(&sf.from, "from", "", "with --shape skill: a synthesis record (JSON file, - for stdin) to fill the body")
	fs.StringVar(&sf.id, "shape", "", "render a new prompt file of this shape ("+strings.Join(agent.ShapeIDs(), "|")+")")
	fs.StringVar(&sf.in.Name, "name", "", "with --shape: the file stem (the skill's directory name)")
	fs.StringVar(&sf.in.Description, "description", "", "with --shape: what it does, one line")
	fs.StringVar(&sf.in.NotFor, "not-for", "", "with --shape: what belongs elsewhere")
	fs.Func("trigger", "with --shape: a phrase for the Use for clause; repeat", func(v string) error {
		sf.in.Triggers = append(sf.in.Triggers, strings.TrimSpace(v))
		return nil
	})
	fs.Func("non-trigger", "with --shape: a near-miss prompt; repeat", func(v string) error {
		sf.in.NonTriggers = append(sf.in.NonTriggers, strings.TrimSpace(v))
		return nil
	})
	fs.Func("task-case", "with --shape: a task and its correct result; repeat", func(v string) error {
		sf.in.TaskCases = append(sf.in.TaskCases, strings.TrimSpace(v))
		return nil
	})
	fs.Func("reference", "with --shape: a references/<stem>.md stub; repeat", func(v string) error {
		sf.in.Refs = append(sf.in.Refs, strings.TrimSpace(v))
		return nil
	})
	return sf
}

func renderShapeBrief(fs *flag.FlagSet, sf *shapeFlags, pos []string) int {
	if !slices.Contains(agent.ShapeIDs(), sf.id) {
		return helptext.Fail("agents brief: unknown --shape %q; known: %s", sf.id, strings.Join(agent.ShapeIDs(), ", "))
	}
	if *sf.schema {
		return printOut(agent.SynthesisExample())
	}
	if len(pos) > 0 || sf.in.Name == "" {
		fs.Usage()
		return 2
	}
	if sf.id == "contract" {
		out, err := agent.ScaffoldContract(paths.ConfigDir(), sf.in.Name, sf.in.Description, *sf.write)
		if err != nil {
			return helptext.Fail("agents brief: %v", err)
		}
		return printOut(out)
	}
	if err := sf.in.ReadSynthesis(sf.from); err != nil {
		return helptext.Fail("agents brief: --from %s: %v", sf.from, err)
	}
	out, err := agent.ScaffoldSkill(paths.ConfigDir(), sf.in, *sf.write)
	if err != nil {
		return helptext.Fail("agents brief: %v", err)
	}
	return printOut(out)
}

func printOut(out string) int {
	if _, err := fmt.Print(out); err != nil {
		return helptext.Fail("agents brief: write output: %v", err)
	}
	return 0
}

func renderAgentsBrief(taskFile string, input agent.BriefInput, handoff string) int {
	task := strings.TrimSpace(input.Objective)
	if taskFile != "" {
		var err error
		if task, err = agent.ReadBrief(taskFile); err != nil {
			return helptext.Fail("agents brief: %v", err)
		}
		if strings.TrimSpace(task) == "" {
			return helptext.Fail("agents brief: --task %q is empty", taskFile)
		}
	}
	input.Task = strings.TrimSpace(task + "\n\n" + handoff)
	out, err := agent.RenderBrief(input)
	if err != nil {
		return helptext.Fail("agents brief: %v", err)
	}
	if _, err := fmt.Print(out); err != nil {
		return helptext.Fail("agents brief: write output: %v", err)
	}
	return 0
}

func printBriefPath(fs *flag.FlagSet, pos []string) int {
	if fs.NFlag() != 1 || len(pos) > 1 {
		fs.Usage()
		return 2
	}
	path, err := agent.NewBriefPath(strings.Join(pos, ""))
	if err != nil {
		return helptext.Fail("agents brief: %v", err)
	}
	if _, err := fmt.Println(path); err != nil {
		return helptext.Fail("agents brief: write path: %v", err)
	}
	return 0
}
