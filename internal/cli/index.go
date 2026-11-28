package cli

import (
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"

	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func cmdInstructionIndex(args []string) int {
	fs := helptext.NewFlagSet("index", helptext.Page{
		Usage: "claude-code index [--format text|json] [--write|--check]",
		About: "List instruction sources and command entry points."})
	format := helptext.FormatFlag(fs)
	write := fs.Bool("write", false, "write docs/INDEX.md from the current sources")
	check := fs.Bool("check", false, "exit 1 when docs/INDEX.md differs from the current sources")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	if fs.NArg() != 0 {
		return helptext.FailUsage("index: takes flags only")
	}
	if *write || *check {
		return indexFile(*write)
	}
	rows, err := instruction.Build(paths.ConfigDir())
	if err != nil {
		return helptext.Fail("index: %v", err)
	}
	if *format == helptext.JSON {
		return helptext.WriteJSONOrFail("index", rows)
	}
	for _, row := range rows {
		fmt.Println(instruction.Line(row))
	}
	return 0
}

func init() { instruction.VerbRows = commandIndexRows }

// indexFile writes docs/INDEX.md, or with write false reports whether it is stale.
func indexFile(write bool) int {
	root := paths.ConfigDir()
	want, stale, err := instruction.Stale(root)
	if err != nil {
		return helptext.Fail("index: %v", err)
	}
	if !stale {
		return 0
	}
	path := instruction.IndexFile(root)
	if !write {
		return helptext.Fail("index: %s is stale; run claude-code index --write", path)
	}
	if err := paths.AtomicWrite(path, []byte(want), 0o644); err != nil {
		return helptext.Fail("index: %v", err)
	}
	fmt.Println("wrote", path)
	return 0
}

// commandIndexRows roots each entry file at its last internal/ or cmd/ element so every build prints the same path.
func commandIndexRows() []instruction.Row {
	var rows []instruction.Row
	for _, cmd := range commands() {
		if cmd.run == nil {
			continue
		}
		row := instruction.Row{Kind: instruction.KindVerb, Need: cmd.name + ": " + strings.Split(cmd.summary, "\n")[0]}
		if fn := runtime.FuncForPC(reflect.ValueOf(cmd.run).Pointer()); fn != nil {
			file, _ := fn.FileLine(fn.Entry())
			file = filepath.ToSlash(file)
			if i := max(strings.LastIndex(file, "/internal/"), strings.LastIndex(file, "/cmd/")); i >= 0 {
				row.File = filepath.Join(paths.ConfigDir(), file[i+1:])
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func instructionIndexSpec() *helptext.Node {
	return &helptext.Node{Flags: []helptext.Flag{helptext.BoolFlag("check"), helptext.CompletionFormatFlag(), helptext.BoolFlag("write")}}
}
