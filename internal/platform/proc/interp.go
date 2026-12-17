package proc

import (
	"cmp"
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

// Interpreter leaves ambiguous version selections to the shim and rechecks project pins on every script.
func Interpreter(name, dir string, env []string) string {
	pathEnv := pathFromEnv(env)
	first := lookPathInEnv(name, pathEnv)
	if first == "" {
		return name
	}
	if name != "python3" || !isShimBinary(first) || !strings.Contains(first, "pyenv") || envVal(env, "PYENV_DIR") != "" {
		return first
	}
	return cmp.Or(resolvePyenvPython(first, dir, pathEnv, env), first)
}

func isShimBinary(path string) bool {
	parent := filepath.Base(filepath.Dir(path))
	return parent == "shims" || strings.Contains(path, "/shims/")
}

func resolvePyenvPython(shimPath, dir, pathEnv string, env []string) string {
	root := cmp.Or(envVal(env, "PYENV_ROOT"), filepath.Dir(filepath.Dir(shimPath)))
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	ver := pyenvVersion(root, abs, env)
	if ver == "" || ver == "system" {
		return nextNonShimInPath("python3", pathEnv)
	}
	if p := filepath.Join(root, "versions", ver, "bin", "python3"); isExecFile(p) {
		return p
	}
	return ""
}

func pyenvVersion(root, dir string, env []string) string {
	if v := firstPyenvToken(envVal(env, "PYENV_VERSION")); v != "" {
		return v
	}
	for cur := filepath.Clean(dir); cur != "" && cur != "." && cur != string(filepath.Separator); {
		if v := readPyenvVersionFile(filepath.Join(cur, ".python-version")); v != "" {
			return v
		}
		next := filepath.Dir(cur)
		if next == cur {
			break
		}
		cur = next
	}
	return readPyenvVersionFile(filepath.Join(root, "version"))
}

func readPyenvVersionFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return firstPyenvToken(line)
	}
	return ""
}

func firstPyenvToken(raw string) string {
	tok, _, _ := strings.Cut(strings.TrimSpace(raw), ":")
	fields := strings.Fields(tok)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func pathFromEnv(env []string) string {
	if v := envVal(env, "PATH"); v != "" {
		return v
	}
	return os.Getenv("PATH")
}

func envVal(env []string, want string) string {
	val := ""
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == want {
			val = v
		}
	}
	return val
}

func lookPathInEnv(name, pathEnv string) string {
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, name)
		if isExecFile(cand) {
			return cand
		}
	}
	return ""
}

func nextNonShimInPath(name, pathEnv string) string {
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, name)
		if !isShimBinary(cand) && isExecFile(cand) {
			return cand
		}
	}
	return ""
}

func isExecFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

// WrapGoSource wraps a Go file, a main-body snippet with imports, or bare statements using fmt.
func WrapGoSource(src string) string {
	if hasGoPackageClause(src) {
		return src
	}
	if strings.Contains(src, "func main(") {
		return "package main\n\n" + src + "\n"
	}
	return "package main\n\nimport \"fmt\"\n\nvar _ = fmt.Sprint\n\nfunc main() {\n" + src + "\n}\n"
}

func hasGoPackageClause(src string) bool {
	for line := range strings.SplitSeq(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "//") {
			continue
		}
		if strings.HasPrefix(trimmed, "/*") {
			_, err := parser.ParseFile(token.NewFileSet(), "", src, parser.PackageClauseOnly)
			return err == nil
		}
		return strings.HasPrefix(trimmed, "package ")
	}
	return false
}

// RunGoSource compiles and executes a Go file or inline source snippet in a private temporary directory.
func RunGoSource(ctx context.Context, dir, code, file string, args, env []string) (Result, error) {
	if strings.TrimSpace(file) != "" && strings.TrimSpace(code) == "" {
		p := file
		if !filepath.IsAbs(p) && dir != "" {
			p = filepath.Join(dir, p)
		}
		return Run(ctx, Spec{Dir: dir, Name: "go", Args: append([]string{"run", p}, args...), Env: env})
	}
	tmpDir, err := os.MkdirTemp("", "proc-go-*")
	if err != nil {
		return Result{ExitCode: -1}, fmt.Errorf("create go script dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	mainFile := filepath.Join(tmpDir, "main.go")
	if err := os.WriteFile(mainFile, []byte(WrapGoSource(code)), 0o600); err != nil {
		return Result{ExitCode: -1}, fmt.Errorf("write go script: %w", err)
	}
	return Run(ctx, Spec{Dir: dir, Name: "go", Args: append([]string{"run", mainFile}, args...), Env: env})
}
