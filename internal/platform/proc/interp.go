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
	"sync"
)

var (
	shimCache sync.Map
	shimMu    sync.Mutex
)

// bashModernTokens lists Bash 4+ constructs that macOS /bin/bash (3.2) does not implement.
var bashModernTokens = []string{
	"declare -A", "declare -n", "declare -l", "declare -u",
	"local -A", "local -n", "typeset -A", "typeset -n",
	"mapfile", "readarray", "coproc", "globstar", "shopt",
	"**", "|&", "&>>", ";;&", ";&",
	"BASH_VERSINFO", "EPOCHSECONDS", "EPOCHREALTIME",
}

// Interpreter resolves name for dir and env, bypassing version-manager shims via static lookup or cached probe.
func Interpreter(ctx context.Context, name, dir string, env []string) string {
	if name != "python3" && name != "node" {
		return name
	}
	key := interpCacheKey(name, dir, env)
	if real, ok := shimCache.Load(key); ok {
		return real.(string)
	}
	pathEnv := pathFromEnv(env)
	first := lookPathInEnv(name, pathEnv)
	if first == "" {
		return name
	}
	if !isShimBinary(first) {
		shimCache.Store(key, first)
		return first
	}
	if static := resolveStaticShim(name, first, dir, pathEnv, env); static != "" {
		shimCache.Store(key, static)
		return static
	}
	return probeShimCached(ctx, key, name, first, dir, env)
}

// ShellInterpreter selects /bin/bash for standard bash scripts and delegates other interpreters to Interpreter.
func ShellInterpreter(ctx context.Context, name, script, dir string, env []string) string {
	if name == "sh" && isExecFile("/bin/sh") {
		if first := lookPathInEnv("sh", pathFromEnv(env)); first == "" || first == "/bin/sh" {
			return "/bin/sh"
		}
	}
	if name == "bash" && !needsModernBash(script) {
		first := lookPathInEnv("bash", pathFromEnv(env))
		if isStandardBashPath(first) && isExecFile("/bin/bash") {
			return "/bin/bash"
		}
		if first != "" {
			return first
		}
	}
	return Interpreter(ctx, name, dir, env)
}

func isStandardBashPath(p string) bool {
	return p == "" || p == "/bin/bash" || p == "/opt/homebrew/bin/bash" || p == "/usr/local/bin/bash"
}

func needsModernBash(script string) bool {
	for _, tok := range bashModernTokens {
		if strings.Contains(script, tok) {
			return true
		}
	}
	if strings.Contains(script, "${") {
		if strings.Contains(script, ",,") || strings.Contains(script, "^^") || strings.Contains(script, "@") {
			return true
		}
	}
	return false
}

func interpCacheKey(name, dir string, env []string) string {
	return strings.Join([]string{
		name, dir,
		envVal(env, "PATH"),
		envVal(env, "VIRTUAL_ENV"),
		envVal(env, "PYENV_VERSION"),
		envVal(env, "PYENV_ROOT"),
	}, "\x00")
}

func isShimBinary(path string) bool {
	parent := filepath.Base(filepath.Dir(path))
	return parent == "shims" || strings.Contains(path, "/shims/")
}

func resolveStaticShim(name, shimPath, dir, pathEnv string, env []string) string {
	if name == "python3" {
		if venv := envVal(env, "VIRTUAL_ENV"); venv != "" {
			if p := filepath.Join(venv, "bin", "python3"); isExecFile(p) {
				return p
			}
		}
		if strings.Contains(shimPath, "pyenv") {
			if p := resolvePyenvPython(shimPath, dir, pathEnv, env); p != "" {
				return p
			}
		}
	}
	return nextNonShimInPath(name, pathEnv)
}

func resolvePyenvPython(shimPath, dir, pathEnv string, env []string) string {
	root := cmp.Or(envVal(env, "PYENV_ROOT"), filepath.Dir(filepath.Dir(shimPath)))
	ver := pyenvVersion(root, dir, env)
	if ver == "" || ver == "system" {
		return nextNonShimInPath("python3", pathEnv)
	}
	if p := filepath.Join(root, "versions", ver, "bin", "python3"); isExecFile(p) {
		return p
	}
	entries, err := os.ReadDir(filepath.Join(root, "versions"))
	if err != nil {
		return ""
	}
	prefix := ver + "."
	for i := len(entries) - 1; i >= 0; i-- {
		if strings.HasPrefix(entries[i].Name(), prefix) {
			if p := filepath.Join(root, "versions", entries[i].Name(), "bin", "python3"); isExecFile(p) {
				return p
			}
		}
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

func probeShimCached(ctx context.Context, key, name, shimPath, dir string, env []string) string {
	shimMu.Lock()
	defer shimMu.Unlock()
	if real, ok := shimCache.Load(key); ok {
		return real.(string)
	}
	args := []string{"-c", "import sys; print(sys.executable)"}
	if name == "node" {
		args = []string{"-p", "process.execPath"}
	}
	res, err := Run(ctx, Spec{Dir: dir, Name: shimPath, Args: args, Env: env})
	real := strings.TrimSpace(string(res.Stdout))
	if err != nil || res.ExitCode != 0 || !filepath.IsAbs(real) {
		return name
	}
	shimCache.Store(key, real)
	return real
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
