package agents

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/codemode"
	"github.com/edotau/claude-code/internal/dispatch/coord"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/verb"
)

const (
	chatroomMCPName    = "claude-code-chatroom"
	chatroomMCPVersion = "1.0.0"
)

// NewChatroomVerb returns the top-level `claude-code chatroom` CLI verb.
func NewChatroomVerb() verb.Verb {
	return verb.Verb{
		Name:    "chatroom",
		Summary: "collaborate across agents and #rooms (history, --follow, send, or --mcp)",
		Run:     runChatroom,
	}
}

func defaultChatroomSender() string {
	return cmp.Or(strings.TrimSpace(os.Getenv("CLAUDE_CODE_AGENT")), strings.TrimSpace(os.Getenv("CLAUDE_CODE_HOOK_AGENT")), "owner")
}

func defaultMCPSender() string {
	return cmp.Or(strings.TrimSpace(os.Getenv("CLAUDE_CODE_AGENT")), strings.TrimSpace(os.Getenv("CLAUDE_CODE_HOOK_AGENT")), "agent")
}

func normalizeChatroomTarget(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" || t == "*" || strings.EqualFold(t, "all") {
		return ""
	}
	if strings.HasPrefix(t, "@") || strings.HasPrefix(t, "#") {
		return t
	}
	switch strings.ToLower(t) {
	case "claude", "gemini", "codex", "copilot", "opencode", "owner":
		return "@" + strings.ToLower(t)
	default:
		return "#" + t
	}
}

type mcpChatroomSendArgs struct {
	To   string `json:"to,omitempty" jsonschema:"Target #room or @agent (defaults to #general)"`
	Text string `json:"text" jsonschema:"Message body to post"`
	From string `json:"from,omitempty" jsonschema:"Sender handle (auto-detected when omitted)"`
	Type string `json:"type,omitempty" jsonschema:"Message type (note, status, done, question, answer)"`
}

type mcpChatroomReadArgs struct {
	Target     string `json:"target,omitempty" jsonschema:"Channel #room or @agent to inspect; empty or * reads all"`
	From       string `json:"from,omitempty" jsonschema:"Reader handle when unread_only is true"`
	SessionID  string `json:"session_id,omitempty" jsonschema:"Optional per-session cursor key when unread_only is true"`
	UnreadOnly bool   `json:"unread_only,omitempty" jsonschema:"When true, return only unread messages and advance cursor"`
	Limit      int    `json:"limit,omitempty" jsonschema:"Maximum messages to return (default 30)"`
}

type mcpChatroomMessagesResult struct {
	Schema   int                 `json:"schema"`
	Messages []subagents.Message `json:"messages"`
}

type mcpChatroomRoomsResult struct {
	Schema int                 `json:"schema"`
	Rooms  []coord.RoomSummary `json:"rooms"`
}

func registerChatroomMCPTools(s *mcp.Server) {
	registerChatroomSendTool(s)
	registerChatroomReadTool(s)
	registerChatroomRoomsTool(s)
}

func registerChatroomSendTool(s *mcp.Server) {
	tool := &mcp.Tool{
		Name:        "chatroom_send",
		Description: "Post a message to a shared #room (default #general) or @agent (@claude, @gemini, @codex, @copilot, @opencode).",
	}
	mcp.AddTool(s, tool, func(_ context.Context, _ *mcp.CallToolRequest, in mcpChatroomSendArgs) (*mcp.CallToolResult, subagents.Message, error) {
		text := strings.TrimSpace(in.Text)
		if text == "" {
			return nil, subagents.Message{}, errors.New("chatroom_send: text is required")
		}
		target := normalizeChatroomTarget(cmp.Or(in.To, "#general"))
		if target == "" {
			target = "#general"
		}
		kind := subagents.MessageType(cmp.Or(strings.TrimSpace(in.Type), "note"))
		if !kind.IsValid() {
			return nil, subagents.Message{}, fmt.Errorf("chatroom_send: invalid type %q", in.Type)
		}
		sent, err := openCoordStore().SendMessage(subagents.Message{
			From: cmp.Or(strings.TrimSpace(in.From), defaultMCPSender()),
			To:   target,
			Type: kind,
			Text: text,
		})
		if err != nil {
			return nil, subagents.Message{}, err
		}
		reply := fmt.Sprintf("sent #%d (%s -> %s): %s", sent.Seq, sent.From, sent.To, verb.OneLine(sent.Text))
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: reply}}}, sent, nil
	})
}

func registerChatroomReadTool(s *mcp.Server) {
	tool := &mcp.Tool{
		Name:        "chatroom_read",
		Description: "Read recent messages from a #room, @agent, or all channels without stealing cursors (or set unread_only=true).",
	}
	mcp.AddTool(s, tool, func(_ context.Context, _ *mcp.CallToolRequest, in mcpChatroomReadArgs) (*mcp.CallToolResult, mcpChatroomMessagesResult, error) {
		store := openCoordStore()
		var msgs []subagents.Message
		var err error
		if in.UnreadOnly {
			reader := cmp.Or(strings.TrimSpace(in.From), defaultMCPSender())
			msgs, err = store.UnreadFor(reader, in.SessionID)
		} else {
			limit := in.Limit
			if limit <= 0 {
				limit = 30
			}
			msgs, err = store.History(normalizeChatroomTarget(in.Target), limit)
		}
		if err != nil {
			return nil, mcpChatroomMessagesResult{}, err
		}
		res := mcpChatroomMessagesResult{Schema: coordMsgSchema, Messages: verb.NonNilSlice(msgs)}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: formatChatroomMessages(msgs)}}}, res, nil
	})
}

func registerChatroomRoomsTool(s *mcp.Server) {
	tool := &mcp.Tool{
		Name:        "chatroom_rooms",
		Description: "List active #rooms and @agent participants with recent message counts and previews.",
		Annotations: codemode.ReadOnlyToolAnn("List Chatrooms and Agents"),
	}
	mcp.AddTool(s, tool, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpChatroomRoomsResult, error) {
		rooms, err := openCoordStore().Rooms()
		if err != nil {
			return nil, mcpChatroomRoomsResult{}, err
		}
		res := mcpChatroomRoomsResult{Schema: coordMsgSchema, Rooms: verb.NonNilSlice(rooms)}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: formatChatroomRooms(rooms)}}}, res, nil
	})
}

func runChatroomMCP(ctx context.Context, streams verb.IO) int {
	ctx, stop := cancelOnSignal(ctx)
	defer stop()
	s := toolmcp.NewServer(chatroomMCPName, chatroomMCPVersion)
	registerChatroomMCPTools(s)
	if err := s.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		return verb.FailRuntime(streams, "chatroom --mcp", err)
	}
	return verb.ExitOK
}

func formatChatroomMessages(msgs []subagents.Message) string {
	if len(msgs) == 0 {
		return "no messages"
	}
	var b strings.Builder
	for _, m := range msgs {
		writeCoordMsgLine(&b, m)
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatChatroomRooms(rooms []coord.RoomSummary) string {
	if len(rooms) == 0 {
		return "no rooms"
	}
	var b strings.Builder
	for _, r := range rooms {
		if r.Messages == 0 {
			fmt.Fprintf(&b, "%-16s (%s, 0 msgs)\n", r.Name, r.Kind)
			continue
		}
		fmt.Fprintf(&b, "%-16s (%s, %d msgs, #%d %s %s: %s)\n",
			r.Name, r.Kind, r.Messages, r.LastSeq, coordClock(r.LastAt), r.LastFrom, r.LastText)
	}
	return strings.TrimRight(b.String(), "\n")
}

func renderCoordRooms(streams verb.IO, cmd string, rooms []coord.RoomSummary, err error, format string) int {
	if err != nil {
		return verb.FailRuntime(streams, cmd, err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, mcpChatroomRoomsResult{Schema: coordMsgSchema, Rooms: verb.NonNilSlice(rooms)})
	}
	fmt.Fprintln(streams.Out, formatChatroomRooms(rooms))
	return verb.ExitOK
}
