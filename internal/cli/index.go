package cli

import (
	"fmt"
	"os"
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
	rows, err := instruction.Build(paths.ConfigDir())
	if err != nil {
		return helptext.Fail("index: %v", err)
	}
	rows = append(rows, commandIndexRows()...)
	if *write || *check {
		return indexFile(rows, *write)
	}
	if *format == helptext.JSON {
		return helptext.WriteJSONOrFail("index", rows)
	}
	for _, row := range rows {
		fmt.Println(instruction.Line(row))
	}
	return 0
}

// indexFile writes docs/INDEX.md, or with write false reports whether it is stale.
func indexFile(rows []instruction.Row, write bool) int {
	root := paths.ConfigDir()
	path, want := filepath.Join(root, "docs", "INDEX.md"), instruction.Markdown(root, rows)
	if have, err := os.ReadFile(path); err == nil && string(have) == want {
		return 0
	}
	if !write {
		return helptext.Fail("index: %s is stale; run claude-code index --write", path)
	}
	if err := paths.AtomicWrite(path, []byte(want), 0o644); err != nil {
		return helptext.Fail("index: %v", err)
	}
	fmt.Println("wrote", path)
	return 0
}

func commandIndexRows() []instruction.Row {
	var rows []instruction.Row
	for _, cmd := range commands() {
		if cmd.run == nil {
			continue
		}
		fn := runtime.FuncForPC(reflect.ValueOf(cmd.run).Pointer())
		if fn == nil {
			continue
		}
		file, _ := fn.FileLine(fn.Entry())
		if !filepath.IsAbs(file) {
			file = filepath.Join(paths.ConfigDir(), strings.TrimPrefix(file, "github.com/edotau/claude-code/"))
		}
		rows = append(rows, instruction.Row{Need: cmd.name + ": " + strings.Split(cmd.summary, "\n")[0], File: file})
	}
	return rows
}

func instructionIndexSpec() *helptext.Node {
	return &helptext.Node{Flags: []helptext.Flag{helptext.BoolFlag("check"), helptext.CompletionFormatFlag(), helptext.BoolFlag("write")}}
}
