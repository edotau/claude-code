package cli

import (
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/agent/msg"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
)

// cmdAgentsMsg is `agents msg [@name|#name] [text|-]`: with text or a file it sends, without it reads what is new.
func cmdAgentsMsg(args []string) int {
	fs := agentsFlags("msg")
	view := msg.MsgViewFlags(fs)
	from := fs.String("from", "", "who you are; default the asked agent, else the session name")
	format := fs.String("format", helptext.Text, "how reads print: text or json")
	askReplies := fs.Bool("ask", false, "after posting, dispatch background replies from room members (@mentions narrow)")
	replyWorker := fs.Bool("reply-worker", false, "internal: run one background room reply worker")
	var files []string
	helptext.ListVar(fs, &files, "file", "PATH", "attach a file (up to 8 MiB); repeatable", false)
	pos, err := helptext.ParseArgs(fs, args)
	if err != nil {
		return helptext.ExitCode(err)
	}
	if *replyWorker {
		return runMsgReplyWorker(pos, *from)
	}
	if code, handled := view.Run(pos, *from, *format, files); handled {
		if *askReplies {
			return helptext.FailUsage("agents msg: --ask applies only when sending a message")
		}
		return code
	}
	return runMsg(pos, *from, *format, files, *askReplies)
}

func runMsgReplyWorker(pos []string, member string) int {
	if len(pos) != 3 || member == "" {
		return helptext.FailUsage("agents msg --reply-worker: want --from <agent> <chat> <seq> <depth>")
	}
	seq, err1 := strconv.ParseInt(pos[1], 10, 64)
	depth, err2 := strconv.Atoi(pos[2])
	if err1 != nil || err2 != nil {
		return helptext.FailUsage("agents msg --reply-worker: invalid seq/depth")
	}
	return msg.RunRoomReplyWorker(pos[0], member, seq, depth)
}

// cmdAgentsMcp is `agents mcp --from <agent>`: the harness tools as a stdio MCP server.
func cmdAgentsMcp(args []string) int {
	fs := agentsFlags("mcp")
	from := fs.String("from", "", "who you are; default the asked agent, else the session name")
	pos, err := helptext.ParseArgs(fs, args)
	if err != nil {
		return helptext.ExitCode(err)
	}
	if len(pos) > 0 {
		return helptext.FailUsage("agents mcp: takes no arguments, got %q", pos[0])
	}
	return msg.ServeHarness(*from)
}

// runMsg sends when there is text or a file, else reads; pos[0] is the @name or #name target when present.
func runMsg(pos []string, from, format string, files []string, askReplies bool) int {
	chats := pos[:min(len(pos), 1)]
	if len(chats) == 1 && !strings.HasPrefix(chats[0], "@") && !strings.HasPrefix(chats[0], "#") {
		return helptext.FailUsage("agents msg: the target is @name (an agent) or '#name' (a room), got %q", pos[0])
	}
	if len(pos) >= 2 && pos[0] == msg.ParentChat { // literal: "-" and "@file" are note text here
		return msg.NoteParent(strings.Join(pos[1:], " "))
	}
	return sendOrReadMsg(pos, from, format, files, askReplies)
}

// sendOrReadMsg posts when there is text or an attachment for a target, else reads the chats' new messages.
func sendOrReadMsg(pos []string, from, format string, files []string, askReplies bool) int {
	chats := pos[:min(len(pos), 1)]
	switch {
	case len(pos) >= 2 || (len(chats) == 1 && len(files) > 0):
		if askReplies {
			return msg.SendMsgAsk(chats[0], strings.Join(pos[1:], " "), from, files)
		}
		return msg.SendMsg(chats[0], strings.Join(pos[1:], " "), from, files)
	case askReplies:
		return helptext.FailUsage("agents msg: --ask requires a message to send")
	case len(files) > 0:
		return helptext.FailUsage("agents msg: --file needs a target, as in @gemini")
	}
	return msg.ReadMsgs(chats, from, format)
}
