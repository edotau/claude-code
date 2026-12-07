package agents

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/verb"
)

func TestExecScriptLanguages(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		lang   string
		script string
		want   string
	}{
		{"bash", `echo "bash:$CODEMODE"`, "bash:on"},
		{"sh", `printf "sh:%s" "$CODEMODE"`, "sh:on"},
		{"python", `import os; print("py:" + os.environ["CODEMODE"])`, "py:on"},
		{"javascript", `console.log("js:" + process.env.CODEMODE)`, "js:on"},
		{"go", `fmt.Println("go-snippet", 2+2)`, "go-snippet 4"},
		{"go", "package main\nimport (\"fmt\"; \"os\")\nfunc main() { fmt.Println(\"go-full:\" + os.Getenv(\"CODEMODE\")) }\n", "go-full:on"},
	}
	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			res, err := execScript(ctx, scriptRequest{Schema: scriptSchema, Language: tc.lang, Script: tc.script})
			if err != nil {
				t.Fatalf("execScript(%s): %v", tc.lang, err)
			}
			if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != tc.want {
				t.Fatalf("execScript(%s) = {exit:%d stdout:%q stderr:%q}, want %q", tc.lang, res.ExitCode, res.Stdout, res.Stderr, tc.want)
			}
		})
	}
	if _, err := execScript(ctx, scriptRequest{Schema: scriptSchema, Language: "ruby", Script: "puts 1"}); err == nil {
		t.Fatal("unsupported language succeeded, want error")
	}
}

func TestCodemodeMCPServer(t *testing.T) {
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := newCodemodeMCPServer().Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = cs.Close() }()
	listed, err := cs.ListTools(ctx, nil)
	if err != nil || len(listed.Tools) != 1 || listed.Tools[0].Name != "run_script" {
		t.Fatalf("ListTools = (%+v, %v), want [run_script]", listed, err)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "run_script",
		Arguments: map[string]any{"language": "go", "script": `fmt.Println("mcp-ok")`},
	})
	if err != nil || res.IsError || len(res.Content) == 0 {
		t.Fatalf("CallTool = (%+v, %v)", res, err)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(tc.Text, "mcp-ok") {
		t.Fatalf("CallTool text = %+v, want mcp-ok", res.Content[0])
	}
	var out, errBuf bytes.Buffer
	if code := runCodemodeMCP(ctx, verb.IO{In: strings.NewReader(""), Out: &out, Err: &errBuf}); code != verb.ExitOK {
		t.Fatalf("runCodemodeMCP(EOF) = %d (stderr=%q), want 0", code, errBuf.String())
	}
}
