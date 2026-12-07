package analyze

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFormatFilesGoInProcess(t *testing.T) {
	dir := t.TempDir()
	goFile := filepath.Join(dir, "messy.go")
	messy := "package p\nfunc   Foo( x int )int{\nreturn x+1\n}\n"
	if err := os.WriteFile(goFile, []byte(messy), 0o644); err != nil {
		t.Fatal(err)
	}
	res := FormatFiles(context.Background(), []string{goFile})
	if len(res.Failures) != 0 || len(res.Pending) != 0 || !slices.Equal(res.Formatted, []string{goFile}) {
		t.Fatalf("FormatFiles(messy.go) = %+v, want Formatted=[%s]", res, goFile)
	}
	got, err := os.ReadFile(goFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "func Foo(x int) int {\n\treturn x + 1\n}") {
		t.Fatalf("formatted go = %q", string(got))
	}
	// Second pass is a no-op (not listed in Formatted).
	again := FormatFiles(context.Background(), []string{goFile})
	if len(again.Formatted) != 0 || len(again.Failures) != 0 {
		t.Fatalf("second pass = %+v, want no-op", again)
	}
}

func TestFormatFilesSkipsUnmanagedAndSyntaxError(t *testing.T) {
	dir := t.TempDir()
	badGo := filepath.Join(dir, "bad.go")
	if err := os.WriteFile(badGo, []byte("package p\nfunc (\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	unmanagedTS := filepath.Join(dir, "app.ts")
	origTS := "const   x=1\n"
	if err := os.WriteFile(unmanagedTS, []byte(origTS), 0o644); err != nil {
		t.Fatal(err)
	}
	res := FormatFiles(context.Background(), []string{badGo, unmanagedTS})
	if len(res.Formatted) != 0 || len(res.Failures) != 1 {
		t.Fatalf("FormatFiles(bad+unmanaged) = %+v, want 1 failure and 0 formatted", res)
	}
	if got, _ := os.ReadFile(unmanagedTS); string(got) != origTS {
		t.Fatalf("unmanaged TS was modified: %q", string(got))
	}
}

func TestFormatFilesLocalFormatterConfigOptIn(t *testing.T) {
	dir := t.TempDir()
	// Project with .prettierrc and fake project-local node_modules/.bin/prettier.
	if err := os.WriteFile(filepath.Join(dir, ".prettierrc"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(dir, "node_modules", ".bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakePrettier := filepath.Join(binDir, "prettier")
	script := "#!/bin/sh\nfile=\"\"\nfor a in \"$@\"; do file=\"$a\"; done\nprintf 'const x = 1;\\n' > \"$file\"\n"
	if err := os.WriteFile(fakePrettier, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	tsFile := filepath.Join(dir, "app.ts")
	if err := os.WriteFile(tsFile, []byte("const   x=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := FormatFiles(context.Background(), []string{tsFile})
	if len(res.Failures) != 0 || !slices.Equal(res.Formatted, []string{tsFile}) {
		t.Fatalf("FormatFiles(managed ts) = %+v, want formatted", res)
	}
	if got, _ := os.ReadFile(tsFile); string(got) != "const x = 1;\n" {
		t.Fatalf("ts content = %q", string(got))
	}
}
