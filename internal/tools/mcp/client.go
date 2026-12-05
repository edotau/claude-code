package mcp

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/platform/httpx"
)

const (
	clientName        = "claude-code"
	clientVersion     = "1.0.0"
	terminateDuration = 2 * time.Second
)

// Connect opens and initializes an MCP client session for the configured transport.
func Connect(ctx context.Context, cfg ServerConfig) (*sdkmcp.ClientSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	transport, err := buildTransport(cfg)
	if err != nil {
		return nil, err
	}
	client := sdkmcp.NewClient(&sdkmcp.Implementation{
		Name:    clientName,
		Version: clientVersion,
	}, nil)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("connect mcp %q: %w", cfg.Name, err)
	}
	return session, nil
}

// ListTools connects to an MCP server, lists its exposed tools with a timeout, and closes the session.
func ListTools(ctx context.Context, cfg ServerConfig) ([]capability.ToolSpec, error) {
	ctx, cancel := context.WithTimeout(ctx, cfg.EffectiveTimeout())
	defer cancel()

	session, err := Connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()

	return collectTools(ctx, session)
}

func collectTools(ctx context.Context, session *sdkmcp.ClientSession) ([]capability.ToolSpec, error) {
	var specs []capability.ToolSpec
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			return nil, fmt.Errorf("list mcp tools: %w", err)
		}
		if tool != nil {
			specs = append(specs, ToolToSpec(tool))
		}
	}
	return specs, nil
}

// ToolToSpec converts an MCP SDK tool definition into a core capability.ToolSpec.
func ToolToSpec(tool *sdkmcp.Tool) capability.ToolSpec {
	if tool == nil {
		return capability.ToolSpec{}
	}
	desc := tool.Description
	if desc == "" {
		desc = tool.Title
	}
	access := capability.AccessWrite
	idempotent := false
	if ann := tool.Annotations; ann != nil {
		if desc == "" {
			desc = ann.Title
		}
		if ann.ReadOnlyHint {
			access = capability.AccessRead
			idempotent = true
		} else {
			idempotent = ann.IdempotentHint
		}
	}
	return capability.ToolSpec{
		Name:        tool.Name,
		Description: desc,
		Access:      access,
		Idempotent:  idempotent,
	}
}

func buildTransport(cfg ServerConfig) (sdkmcp.Transport, error) {
	switch cfg.ResolvedTransport() {
	case capability.TransportStdio:
		// Do not bind stdio process lifetime to handshake ctx; session.Close handles teardown cleanly.
		cmd := exec.Command(cfg.Command, cfg.Args...)
		cmd.WaitDelay = terminateDuration
		if len(cfg.Env) > 0 {
			cmd.Env = mergeEnv(os.Environ(), cfg.Env)
		}
		return &sdkmcp.CommandTransport{
			Command:           cmd,
			TerminateDuration: terminateDuration,
		}, nil
	case capability.TransportHTTP:
		return &sdkmcp.StreamableClientTransport{
			Endpoint:             cfg.URL,
			HTTPClient:           httpx.NewClient(httpx.Options{Timeout: cfg.EffectiveTimeout()}),
			DisableStandaloneSSE: true,
			MaxRetries:           -1,
		}, nil
	case capability.TransportSSE:
		return &sdkmcp.SSEClientTransport{
			Endpoint:   cfg.URL,
			HTTPClient: httpx.NewClient(httpx.Options{Timeout: cfg.EffectiveTimeout()}),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported mcp transport %q", cfg.Transport)
	}
}

func mergeEnv(base []string, overrides map[string]string) []string {
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(base)+len(keys))
	out = append(out, base...)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}
