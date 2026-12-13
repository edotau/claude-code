package pi

import (
	"path/filepath"
	"strconv"
	"strings"
)

// extraToolsJS registers harness native tools on Pi workers (which run with --no-mcp).
const extraToolsJS = `  const CC_BIN = process.env.CLAUDE_CODE_BIN || __CC__;
  const runProc = (bin, argv, stdin, timeout) => new Promise((resolve) => {
    try {
      let stdout = "", stderr = "";
      const child = spawn(bin, argv, { cwd: process.cwd(), env: process.env, stdio: ["pipe", "pipe", "pipe"], timeout });
      child.stdout.on("data", (c) => (stdout += c));
      child.stderr.on("data", (c) => (stderr += c));
      child.on("error", (e) => resolve({ code: -1, stdout, stderr: String(e) }));
      child.on("close", (code) => resolve({ code: code ?? -1, stdout, stderr }));
      child.stdin.on("error", () => {});
      if (stdin !== null) child.stdin.end(stdin); else child.stdin.end();
    } catch (e) { resolve({ code: -1, stdout: "", stderr: String(e) }); }
  });
  const strArr = (v) => Array.isArray(v) ? v.filter((x) => typeof x === "string" && x.trim()).map((x) => x.trim()) : [];
  if (__WANT_SEARCH__) {
    pi.registerTool({
      name: "glob",
      label: "Glob",
      description: "Fast file pattern matching across the repository respecting .gitignore (e.g. \"**/*.go\", \"agents/*.md\").",
      promptSnippet: "Match file paths by glob pattern",
      parameters: {
        type: "object",
        required: ["pattern"],
        properties: {
          pattern: { type: "string", description: "Glob pattern to match files against" },
          path: { type: "string", description: "Optional directory to search within (defaults to cwd)" },
          limit: { type: "integer", description: "Maximum matching paths to return (default 200)" }
        }
      },
      async execute(_id, params) {
        const pat = String((params && params.pattern) || "*").trim() || "*";
        const dir = String((params && params.path) || "").trim();
        const cap = Math.min(Math.max(1, Number(params && params.limit) || 200), 1000);
        const argv = ["--files", "--hidden", "-g", "!.git", "-g", pat];
        if (dir) argv.push(dir);
        const ran = await runProc("rg", argv, null, 15000);
        if (ran.code !== 0 && ran.code !== 1) {
          return { content: [{ type: "text", text: (ran.stderr || "").trim() || ("glob exit " + ran.code) }], isError: true };
        }
        const all = (ran.stdout || "").split("\n").map((s) => s.trim()).filter(Boolean);
        const shown = all.slice(0, cap);
        if (all.length > cap) shown.push("[truncated: showing " + cap + " of " + all.length + " matches]");
        return { content: [{ type: "text", text: shown.length > 0 ? shown.join("\n") : "no matches" }] };
      }
    });
    pi.registerTool({
      name: "websearch",
      label: "Web Search",
      description: "Search the web via the harness Tavily/Brave router for documentation, releases, issues, and facts.",
      promptSnippet: "Search public web pages and documentation",
      parameters: {
        type: "object",
        required: ["query"],
        properties: {
          query: { type: "string", description: "Search query string" },
          include_domain: { type: "string", description: "Optional comma-separated domains to restrict results to" },
          exclude_domain: { type: "string", description: "Optional comma-separated domains to exclude" },
          max: { type: "integer", description: "Maximum results (default 5)" },
          answer: { type: "boolean", description: "Include a synthesized summary when supported" }
        }
      },
      async execute(_id, params) {
        const q = String((params && params.query) || "").trim();
        if (!q) return { content: [{ type: "text", text: "websearch: query is required" }], isError: true };
        const argv = ["network", "websearch", q];
        if (params && params.include_domain) argv.push("--include-domain", String(params.include_domain));
        if (params && params.exclude_domain) argv.push("--exclude-domain", String(params.exclude_domain));
        if (params && params.max) argv.push("--max", String(Math.max(1, Number(params.max) || 5)));
        if (params && params.answer) argv.push("--answer");
        const ran = await runProc(CC_BIN, argv, null, 30000);
        const text = (ran.stdout || "").trim() || (ran.stderr || "").trim() || ("exit " + ran.code);
        return { content: [{ type: "text", text }], isError: ran.code !== 0 };
      }
    });
    pi.registerTool({
      name: "graph_slice",
      label: "Graph Slice",
      description: "Extract complete enclosing Go/Python/TypeScript/Markdown declaration bodies plus direct caller spans in one call.",
      promptSnippet: "Slice complete symbol or file:line declarations with callers",
      parameters: {
        type: "object",
        properties: {
          targets: { type: "array", items: { type: "string" }, description: "File:line, file#sym, file path, symbol names, or path scopes when grep is set" },
          grep: { type: "string", description: "Search pattern whose matching enclosing declarations are sliced in one call" },
          fixed_strings: { type: "boolean", description: "Treat grep pattern as a literal string" },
          callers: { type: "integer", description: "Maximum direct callers per symbol (default 5, 0 disables)" },
          no_callers: { type: "boolean", description: "Omit direct caller spans" },
          max_lines: { type: "integer", description: "Maximum lines per sliced body (default 160, -1 unbounded)" },
          tests: { type: "boolean", description: "Include test symbols and test callers" }
        }
      },
      async execute(_id, params) {
        const p = params || {};
        const targets = strArr(p.targets);
        const grep = typeof p.grep === "string" ? p.grep.trim() : "";
        if (targets.length === 0 && !grep) {
          return { content: [{ type: "text", text: "graph_slice: provide targets or grep" }], isError: true };
        }
        const argv = ["graph", "slice"];
        if (grep) {
          argv.push("--grep", grep);
          if (p.fixed_strings) argv.push("--fixed-strings");
        }
        if (p.no_callers) argv.push("--no-callers");
        else if (typeof p.callers === "number" && Number.isFinite(p.callers)) argv.push("--callers", String(Math.max(0, Math.floor(p.callers))));
        if (typeof p.max_lines === "number" && Number.isFinite(p.max_lines)) argv.push("--max-lines", String(Math.floor(p.max_lines) < 0 ? 0 : Math.floor(p.max_lines)));
        if (p.tests) argv.push("--tests");
        argv.push(...targets);
        const ran = await runProc(CC_BIN, argv, null, 30000);
        const text = (ran.stdout || "").trim() || (ran.stderr || "").trim() || ("exit " + ran.code);
        return { content: [{ type: "text", text }], isError: ran.code !== 0 };
      }
    });
    pi.registerTool({
      name: "ctx_search",
      label: "Context Search",
      description: "Search local SQLite external-content FTS5 (Porter BM25 + Trigram RRF) across spilled outputs, logs, files, directories, and URLs.",
      promptSnippet: "Search off-context FTS5 spilled outputs, logs, and files",
      parameters: {
        type: "object",
        properties: {
          queries: { type: "array", items: { type: "string" }, description: "Search queries matched via Porter BM25 + Trigram RRF" },
          query: { type: "string", description: "Single search query shorthand" },
          paths: { type: "array", items: { type: "string" }, description: "Files, directories, or URLs to JIT-index and search" },
          path: { type: "string", description: "Single target path or URL shorthand" },
          depth: { type: "integer", description: "Directory scan depth (default 2)" },
          scope: { type: "string", enum: ["worktree", "session", "all"], description: "Search scope when paths are omitted" },
          limit: { type: "integer", description: "Maximum snippets returned (default 5)" },
          offset: { type: "integer", description: "Result offset" },
          reverse: { type: "boolean", description: "Tail-first ordering for logs and traces" }
        }
      },
      async execute(_id, params) {
        const p = params || {};
        const queries = [...strArr(p.queries), ...(typeof p.query === "string" && p.query.trim() ? [p.query.trim()] : [])];
        if (queries.length === 0) return { content: [{ type: "text", text: "ctx_search: provide queries or query" }], isError: true };
        const paths = [...strArr(p.paths), ...(typeof p.path === "string" && p.path.trim() ? [p.path.trim()] : [])];
        const argv = ["ctx", "search"];
        for (const x of paths) argv.push("--path", x);
        if (typeof p.depth === "number" && Number.isFinite(p.depth)) argv.push("--depth", String(Math.max(0, Math.floor(p.depth))));
        if (typeof p.scope === "string" && p.scope.trim()) argv.push("--scope", p.scope.trim());
        if (typeof p.limit === "number" && Number.isFinite(p.limit)) argv.push("--limit", String(Math.max(1, Math.floor(p.limit))));
        if (typeof p.offset === "number" && Number.isFinite(p.offset)) argv.push("--offset", String(Math.max(0, Math.floor(p.offset))));
        if (p.reverse) argv.push("--reverse");
        argv.push("--", ...queries);
        const ran = await runProc(CC_BIN, argv, null, 30000);
        const text = (ran.stdout || "").trim() || (ran.stderr || "").trim() || ("exit " + ran.code);
        return { content: [{ type: "text", text }], isError: ran.code !== 0 };
      }
    });
    if (typeof extraTools !== "undefined") extraTools.push("glob", "websearch", "graph_slice", "ctx_search");
  }
  if (__WANT_GOROUTINES__) {
    pi.registerTool({
      name: "run_goroutines",
      label: "Run Goroutines",
      description: "Run non-sequential tasks concurrently in Go goroutines as a barrier-free DAG inside this single agent (no subagent overhead). Tasks declare key, optional after/owns, and script (reading CODEMODE_DEPS), call (<server>.<tool>), slice, or prompt.",
      promptSnippet: "Run independent scripts, slices, or tool calls concurrently in Go goroutines",
      parameters: {
        type: "object",
        required: ["tasks"],
        properties: {
          concurrency: { type: "integer", description: "Max concurrent goroutines (default 8)" },
          policy: { type: "string", enum: ["all", "fail_fast", "best_effort"], description: "Failure policy" },
          timeout_ms: { type: "integer", description: "Overall wall-clock timeout in ms" },
          tasks: {
            type: "array",
            items: {
              type: "object",
              required: ["key"],
              properties: {
                key: { type: "string" },
                after: { type: "array", items: { type: "string" } },
                owns: { type: "array", items: { type: "string" } },
                read_only: { type: "boolean" },
                language: { type: "string", enum: ["bash", "sh", "python", "javascript", "go"] },
                script: { type: "string" },
                call: { type: "string" },
                args: { type: "object" },
                slice: {
                  type: "object",
                  properties: {
                    target: { type: "string" },
                    targets: { type: "array", items: { type: "string" } },
                    grep: { type: "string" },
                    fixed_strings: { type: "boolean" },
                    limit: { type: "integer" },
                    max_lines: { type: "integer" },
                    context_lines: { type: "integer" },
                    callers: { type: "integer" },
                    no_callers: { type: "boolean" },
                    tests: { type: "boolean" }
                  }
                },
                prompt: { type: "string" },
                system_prompt: { type: "string" },
                timeout_ms: { type: "integer" }
              }
            }
          }
        }
      },
      async execute(_id, params) {
        const timeout = Math.min(Math.max(1000, Number(params && params.timeout_ms) || 120000), 600000) + 10000;
        const ran = await runProc(CC_BIN, ["agents", "codemode", "--goroutines", "-"], JSON.stringify(params || {}), timeout);
        let text = (ran.stdout || "").trim() || (ran.stderr || "").trim() || ("exit " + ran.code);
        try {
          const doc = JSON.parse(ran.stdout);
          if (doc && Array.isArray(doc.tasks)) {
            const lines = ["goroutines: status=" + doc.status + " tasks=" + doc.tasks.length + " duration_ms=" + (doc.duration_ms || 0)];
            for (const t of doc.tasks) {
              lines.push("--- [" + t.key + "] status=" + t.status + " (" + (t.duration_ms || 0) + "ms) ---");
              if (t.error) lines.push("error: " + t.error);
              if (t.output && typeof t.output.stdout === "string" && t.output.stdout.trim()) lines.push(t.output.stdout.trim());
              else if (t.output !== undefined && t.output !== null) lines.push(JSON.stringify(t.output));
            }
            text = lines.join("\n");
          }
        } catch {}
        return { content: [{ type: "text", text }], isError: ran.code !== 0 };
      }
    });
    pi.registerTool({
      name: "ctx_batch",
      label: "Context Batch",
      description: "Run multiple shell commands concurrently, index combined output into ctx_search, and return RRF-filtered snippets or a compact preview.",
      promptSnippet: "Run shell commands concurrently and index output into ctx_search",
      parameters: {
        type: "object",
        required: ["commands"],
        properties: {
          commands: { type: "array", items: { type: "string" }, description: "Shell commands to run concurrently and index" },
          queries: { type: "array", items: { type: "string" }, description: "Optional RRF queries to filter combined output" },
          serial: { type: "boolean", description: "Run commands sequentially instead of in parallel" },
          limit: { type: "integer", description: "Max matched chunks when queries are provided" }
        }
      },
      async execute(_id, params) {
        const p = params || {};
        const cmds = strArr(p.commands);
        if (cmds.length === 0) return { content: [{ type: "text", text: "ctx_batch: provide commands" }], isError: true };
        const argv = ["ctx", "batch"];
        for (const q of strArr(p.queries)) argv.push("--query", q);
        if (p.serial) argv.push("--serial");
        if (typeof p.limit === "number" && Number.isFinite(p.limit)) argv.push("--limit", String(Math.max(1, Math.floor(p.limit))));
        argv.push("--", ...cmds);
        const ran = await runProc(CC_BIN, argv, null, 120000);
        const text = (ran.stdout || "").trim() || (ran.stderr || "").trim() || ("exit " + ran.code);
        return { content: [{ type: "text", text }], isError: ran.code !== 0 };
      }
    });
    pi.registerTool({
      name: "verify_changes",
      label: "Verify Changes",
      description: "Run touched-scope gofmt, build, vet, graph check, caps, markdown, mods, and optional tests concurrently.",
      promptSnippet: "Run parallel touched-scope readiness verification",
      parameters: {
        type: "object",
        properties: {
          paths: { type: "array", items: { type: "string" }, description: "Optional repo paths instead of git diff" },
          base: { type: "string", description: "Base git ref for touched discovery (default main)" },
          all: { type: "boolean", description: "Check entire repo instead of touched files" },
          test: { type: "boolean", description: "Also run go test -race on touched packages" }
        }
      },
      async execute(_id, params) {
        const p = params || {};
        const argv = ["review", "verify"];
        if (typeof p.base === "string" && p.base.trim()) argv.push("--base", p.base.trim());
        if (p.all) argv.push("--all");
        if (p.test) argv.push("--test");
        argv.push(...strArr(p.paths));
        const ran = await runProc(CC_BIN, argv, null, 180000);
        const text = (ran.stdout || "").trim() || (ran.stderr || "").trim() || ("exit " + ran.code);
        return { content: [{ type: "text", text }], isError: ran.code !== 0 };
      }
    });
    pi.registerTool({
      name: "run_script",
      label: "Run Script",
      description: "Run a bash, sh, python, javascript, or go script through the harness with raw output (no rtk rewrite). Pass read_only: true for inspection scripts.",
      promptSnippet: "Run a multi-language script with raw output",
      parameters: {
        type: "object",
        required: ["script"],
        properties: {
          language: { type: "string", enum: ["bash", "sh", "python", "javascript", "go"], description: "Interpreter for the script (default bash)" },
          script: { type: "string", description: "Script source" },
          read_only: { type: "boolean", description: "True when the script makes no file edits (skips post-run format/lint scan)" },
          timeout_ms: { type: "integer", description: "Wall-clock limit in ms" }
        }
      },
      async execute(_id, params) {
        const p = params || {};
        const script = typeof p.script === "string" ? p.script : "";
        if (!script.trim()) return { content: [{ type: "text", text: "run_script: script is empty" }], isError: true };
        const timeoutMs = Math.min(Math.max(1000, Number(p.timeout_ms) || 120000), 600000);
        const req = {
          schema: 1,
          ability: "code_mode",
          session: process.env.CLAUDE_CODE_DISPATCH_ID || "",
          language: typeof p.language === "string" && p.language.trim() ? p.language.trim() : "bash",
          script,
          ...(p.read_only ? { read_only: true } : {}),
          timeout_ms: timeoutMs
        };
        const ran = await runProc(CC_BIN, ["agents", "codemode", "--exec", "--format", "json"], JSON.stringify(req), timeoutMs + 10000);
        try {
          const r = JSON.parse(ran.stdout);
          const parts = [];
          if (r.stdout) parts.push(String(r.stdout).trimEnd());
          if (r.stderr) parts.push("[stderr]\n" + String(r.stderr).trimEnd());
          if (Array.isArray(r.formatted) && r.formatted.length > 0) parts.push("[formatted] " + r.formatted.join(", "));
          if (Array.isArray(r.lint) && r.lint.length > 0) parts.push("[lint]\n" + r.lint.join("\n"));
          const tail = ["exit " + (r.exit_code ?? ran.code)];
          if (r.duration_ms > 0) tail.push(r.duration_ms + "ms");
          if (r.truncated) tail.push("output truncated");
          parts.push("[" + tail.join(", ") + "]");
          return { content: [{ type: "text", text: parts.join("\n") }], isError: (r.exit_code ?? ran.code) !== 0 };
        } catch {
          const text = (ran.stdout || "").trim() || (ran.stderr || "").trim() || ("exit " + ran.code);
          return { content: [{ type: "text", text }], isError: ran.code !== 0 };
        }
      }
    });
    if (typeof extraTools !== "undefined") extraTools.push("run_goroutines", "ctx_batch", "verify_changes", "run_script");
  }
`

func extraToolsSource(hookBin string, wantSearch, wantGoroutines bool) string {
	if !wantSearch && !wantGoroutines {
		return ""
	}
	ccBin := "claude-code"
	if hookBin != "" {
		ccBin = filepath.Join(filepath.Dir(hookBin), "claude-code")
	}
	r := strings.NewReplacer(
		"__CC__", strconv.Quote(ccBin),
		"__WANT_SEARCH__", strconv.FormatBool(wantSearch),
		"__WANT_GOROUTINES__", strconv.FormatBool(wantGoroutines),
	)
	return r.Replace(extraToolsJS)
}
