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
		About: "List instruction sources; --write renders docs/INDEX.md and generated prompts."})
	format := helptext.FormatFlag(fs)
	write := fs.Bool("write", false, "write docs/INDEX.md and generated prompts from the sources")
	check := fs.Bool("check", false, "exit 1 when a generated file differs from its sources")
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

// indexFile writes the stale generated files (docs/INDEX.md, handback schema, prompts), or without write lists them.
func indexFile(write bool) int {
	root := paths.ConfigDir()
	stale, err := instruction.Stale(root)
	if err != nil {
		return helptext.Fail("index: %v", err)
	}
	if !write && len(stale) > 0 {
		names := make([]string, len(stale))
		for i, f := range stale {
			names[i] = f.Path
		}
		return helptext.Fail("index: stale: %s; run claude-code index --write", strings.Join(names, ", "))
	}
	for _, f := range stale {
		path := filepath.Join(root, filepath.FromSlash(f.Path))
		if err := paths.AtomicWrite(path, []byte(f.Body), 0o644); err != nil {
			return helptext.Fail("index: %v", err)
		}
		fmt.Println("wrote", path)
		if f.Path == instruction.HandbackSchemaFile {
			fmt.Println("index: the prompts embed this schema at build: rebuild claude-code, then run index --write again")
		}
	}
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
