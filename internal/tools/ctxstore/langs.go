package ctxstore

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/memo"
)

func chunkBrace(text, filePath string) []memo.CtxChunk {
	lines := strings.Split(text, "\n")
	var chunks []memo.CtxChunk
	var cur []string
	startLine, curBytes, depth := 1, 0, 0
	scopeLabel := fallbackLabel(filePath, "code")
	flush := func(endLine int) {
		if len(cur) == 0 {
			return
		}
		chunks = append(chunks, memo.CtxChunk{
			StartLine: startLine, EndLine: endLine, Context: scopeLabel,
			Kind: "code_decl", Text: strings.Join(cur, "\n"),
		})
		cur, curBytes = nil, 0
	}
	for i, line := range lines {
		lineNum := i + 1
		trim := strings.TrimSpace(line)
		if depth == 0 {
			if hdr, ok := detectBraceDecl(trim); ok {
				if curBytes >= defaultSoftChunkBytes/2 || (len(cur) > 0 && !onlyComments(cur)) {
					flush(lineNum - 1)
				}
				scopeLabel = hdr
			}
		}
		if len(cur) == 0 {
			startLine = lineNum
		}
		cur = append(cur, line)
		curBytes += len(line) + 1
		openCount, closeCount := countCodeBraces(trim)
		prevDepth := depth
		depth = max(0, depth+openCount-closeCount)
		if prevDepth > 0 && depth == 0 && curBytes >= 512 {
			flush(lineNum)
			scopeLabel = fallbackLabel(filePath, "code")
		} else if depth == 0 && curBytes >= defaultSoftChunkBytes && trim == "" {
			flush(lineNum)
		}
	}
	flush(len(lines))
	return chunks
}

func detectBraceDecl(trim string) (string, bool) {
	if trim == "" || strings.HasPrefix(trim, "//") || strings.HasPrefix(trim, "/*") || strings.HasPrefix(trim, "*") {
		return "", false
	}
	for _, kw := range []string{
		"export async function ", "export function ", "async function ", "function ",
		"export class ", "export interface ", "export type ", "export const ",
		"class ", "interface ", "struct ", "enum ", "trait ", "impl ",
		"pub async fn ", "pub fn ", "async fn ", "fn ", "func ",
		"public class ", "private class ", "protected ", "public ",
	} {
		if strings.HasPrefix(trim, kw) {
			return shortDeclHeader(trim), true
		}
	}
	return "", false
}

func shortDeclHeader(trim string) string {
	if idx := strings.IndexByte(trim, '{'); idx > 0 {
		trim = strings.TrimSpace(trim[:idx])
	}
	if len(trim) > 96 {
		return trim[:96]
	}
	return trim
}

func onlyComments(lines []string) bool {
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t != "" && !strings.HasPrefix(t, "//") && !strings.HasPrefix(t, "/*") && !strings.HasPrefix(t, "*") && !strings.HasPrefix(t, "#") && !strings.HasPrefix(t, "@") {
			return false
		}
	}
	return true
}

func countCodeBraces(trim string) (opens, closes int) {
	if strings.HasPrefix(trim, "//") {
		return 0, 0
	}
	quote := byte(0)
	for i := 0; i < len(trim); i++ {
		c := trim[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(trim) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '/' && i+1 < len(trim) && trim[i+1] == '/' {
			break
		}
		switch c {
		case '"', '\'', '`':
			quote = c
		case '{':
			opens++
		case '}':
			closes++
		}
	}
	return opens, closes
}

func chunkIndent(text, filePath, lang string) []memo.CtxChunk {
	lines := strings.Split(text, "\n")
	var chunks []memo.CtxChunk
	var cur []string
	startLine, curBytes := 1, 0
	ctxLabel := fallbackLabel(filePath, lang)
	classLabel := ""
	flush := func(endLine int) {
		if len(cur) == 0 {
			return
		}
		chunks = append(chunks, memo.CtxChunk{
			StartLine: startLine, EndLine: endLine, Context: ctxLabel,
			Kind: "code_decl", Text: strings.Join(cur, "\n"),
		})
		cur, curBytes = nil, 0
	}
	for i, line := range lines {
		lineNum := i + 1
		trim := strings.TrimSpace(line)
		indent := leadingIndent(line)
		if nextCtx, nextClass, hit := matchIndentScope(trim, classLabel, indent); hit {
			if !onlyComments(cur) {
				flush(lineNum - 1)
			}
			ctxLabel, classLabel = nextCtx, nextClass
		}
		if len(cur) == 0 {
			startLine = lineNum
		}
		cur = append(cur, line)
		curBytes += len(line) + 1
		if indent == 0 && curBytes >= defaultSoftChunkBytes && trim == "" {
			flush(lineNum)
		}
	}
	flush(len(lines))
	return chunks
}

func matchIndentScope(trim, classLabel string, indent int) (ctxLabel, nextClass string, hit bool) {
	if indent == 0 && (strings.HasPrefix(trim, "class ") || strings.HasPrefix(trim, "module ")) {
		cls := shortDeclHeader(strings.TrimSuffix(trim, ":"))
		return cls, cls, true
	}
	if (indent == 0 || (classLabel != "" && indent <= 4)) && isIndentDef(trim) {
		hdr := shortDeclHeader(strings.TrimSuffix(trim, ":"))
		if indent == 0 || classLabel == "" {
			return hdr, "", true
		}
		return classLabel + " > " + hdr, classLabel, true
	}
	return "", classLabel, false
}

func isIndentDef(trim string) bool {
	return strings.HasPrefix(trim, "def ") || strings.HasPrefix(trim, "async def ")
}

func leadingIndent(line string) int {
	n := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

func chunkShell(text, filePath string) []memo.CtxChunk {
	return chunkByBoundary(text, filePath, "shell_block", func(line string) (string, bool) {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "function ") {
			return shortDeclHeader(trim), true
		}
		if idx := strings.Index(trim, "()"); idx > 0 && !strings.ContainsAny(trim[:idx], " \t=") {
			return trim[:idx] + "()", true
		}
		return "", false
	})
}

func chunkSQL(text, filePath string) []memo.CtxChunk {
	return chunkByBoundary(text, filePath, "sql_stmt", func(line string) (string, bool) {
		up := strings.ToUpper(strings.TrimSpace(line))
		for _, kw := range []string{"CREATE ", "ALTER ", "DROP ", "INSERT ", "SELECT ", "WITH "} {
			if strings.HasPrefix(up, kw) {
				return shortDeclHeader(strings.TrimSpace(line)), true
			}
		}
		return "", false
	})
}

func chunkStructured(text, filePath, format string) []memo.CtxChunk {
	return chunkByBoundary(text, filePath, format+"_section", func(line string) (string, bool) {
		if len(line) == 0 || line[0] == ' ' || line[0] == '\t' || line[0] == '#' {
			return "", false
		}
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "[") && strings.HasSuffix(trim, "]") {
			return trim, true
		}
		if colon := strings.IndexByte(trim, ':'); colon > 0 && colon < 64 {
			return strings.Trim(trim[:colon], `"' `), true
		}
		return "", false
	})
}

func chunkJSONL(text, filePath string) []memo.CtxChunk {
	lines := strings.Split(text, "\n")
	var chunks []memo.CtxChunk
	var cur []string
	startLine, curBytes := 1, 0
	base := fallbackLabel(filePath, "jsonl")
	flush := func(endLine int) {
		if len(cur) == 0 {
			return
		}
		chunks = append(chunks, memo.CtxChunk{
			StartLine: startLine, EndLine: endLine, Context: base,
			Kind: "jsonl_batch", Text: strings.Join(cur, "\n"),
		})
		cur, curBytes = nil, 0
	}
	for i, line := range lines {
		if curBytes+len(line)+1 > defaultSoftChunkBytes && len(cur) > 0 {
			flush(i)
		}
		if len(cur) == 0 {
			startLine = i + 1
		}
		cur = append(cur, line)
		curBytes += len(line) + 1
	}
	flush(len(lines))
	return chunks
}

func chunkDiff(text, filePath string) []memo.CtxChunk {
	lines := strings.Split(text, "\n")
	var chunks []memo.CtxChunk
	var cur []string
	startLine, curBytes := 1, 0
	fileHdr := fallbackLabel(filePath, "diff")
	ctxLabel := fileHdr
	flush := func(endLine int) {
		if len(cur) == 0 {
			return
		}
		chunks = append(chunks, memo.CtxChunk{
			StartLine: startLine, EndLine: endLine, Context: ctxLabel,
			Kind: "diff_hunk", Text: strings.Join(cur, "\n"),
		})
		cur, curBytes = nil, 0
	}
	for i, line := range lines {
		lineNum := i + 1
		if strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "--- a/") {
			flush(lineNum - 1)
			fileHdr = strings.TrimSpace(line)
			ctxLabel = fileHdr
			startLine = lineNum
		} else if strings.HasPrefix(line, "@@ ") {
			if curBytes >= defaultSoftChunkBytes/2 {
				flush(lineNum - 1)
				startLine = lineNum
			}
			ctxLabel = fileHdr + " " + shortDeclHeader(strings.TrimSpace(line))
		}
		if len(cur) == 0 {
			startLine = lineNum
		}
		cur = append(cur, line)
		curBytes += len(line) + 1
	}
	flush(len(lines))
	return chunks
}

// chunkLogs groups log entries while keeping stack traces, Go panics, and Python tracebacks attached to their entry.
func chunkLogs(text, filePath string) []memo.CtxChunk {
	lines := strings.Split(text, "\n")
	var chunks []memo.CtxChunk
	var cur []string
	startLine, curBytes := 1, 0
	ctxLabel := fallbackLabel(filePath, "log")
	inTrace := false
	flush := func(endLine int) {
		if len(cur) == 0 {
			return
		}
		chunks = append(chunks, memo.CtxChunk{
			StartLine: startLine, EndLine: endLine, Context: ctxLabel,
			Kind: "log_event", Text: strings.Join(cur, "\n"),
		})
		cur, curBytes = nil, 0
	}
	for i, line := range lines {
		lineNum := i + 1
		isEntry := looksLikeLogLine(line)
		isTrace := isStackTraceContinuation(line)
		if isEntry && !isTrace && len(cur) > 0 && curBytes >= 2048 {
			flush(lineNum - 1)
			ctxLabel = shortDeclHeader(strings.TrimSpace(line))
			inTrace = false
		} else if len(cur) == 0 && isEntry {
			ctxLabel = shortDeclHeader(strings.TrimSpace(line))
		} else if !inTrace && curBytes+len(line)+1 > defaultHardChunkBytes && len(cur) > 0 {
			flush(lineNum - 1)
		}
		inTrace = isTrace
		if len(cur) == 0 {
			startLine = lineNum
		}
		cur = append(cur, line)
		curBytes += len(line) + 1
	}
	flush(len(lines))
	return chunks
}

func looksLikeLogSample(text string) bool {
	checked, hits := 0, 0
	for line := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		checked++
		if looksLikeLogLine(line) || isStackTraceContinuation(line) {
			hits++
		}
		if checked >= 12 {
			break
		}
	}
	return hits >= 2
}

func looksLikeLogLine(line string) bool {
	s := strings.TrimLeft(line, " [")
	if len(s) >= 10 && isDigit(s[0]) && isDigit(s[1]) && isDigit(s[2]) && isDigit(s[3]) &&
		(s[4] == '-' || s[4] == '/' || s[4] == '.') && isDigit(s[5]) && isDigit(s[6]) {
		return true
	}
	if len(s) >= 8 && isDigit(s[0]) && isDigit(s[1]) && s[2] == ':' && isDigit(s[3]) && isDigit(s[4]) && s[5] == ':' {
		return true
	}
	up := strings.ToUpper(s[:min(len(s), 16)])
	for _, lvl := range []string{"INFO", "WARN", "ERROR", "FATAL", "DEBUG", "TRACE", "PANIC", "CRITICAL", "=== COMMAND:"} {
		if strings.HasPrefix(up, lvl) {
			return true
		}
	}
	return false
}

func isStackTraceContinuation(line string) bool {
	if strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "  at ") {
		return true
	}
	trim := strings.TrimSpace(line)
	for _, pfx := range []string{"goroutine ", "panic:", "Traceback (most recent", "Caused by:", "File \"", "--- FAIL:"} {
		if strings.HasPrefix(trim, pfx) {
			return true
		}
	}
	return false
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

func chunkByBoundary(text, filePath, kind string, match func(string) (string, bool)) []memo.CtxChunk {
	lines := strings.Split(text, "\n")
	var chunks []memo.CtxChunk
	var cur []string
	startLine, curBytes := 1, 0
	ctxLabel := fallbackLabel(filePath, kind)
	flush := func(endLine int) {
		if len(cur) == 0 {
			return
		}
		chunks = append(chunks, memo.CtxChunk{
			StartLine: startLine, EndLine: endLine, Context: ctxLabel,
			Kind: kind, Text: strings.Join(cur, "\n"),
		})
		cur, curBytes = nil, 0
	}
	for i, line := range lines {
		lineNum := i + 1
		if hdr, ok := match(line); ok {
			if curBytes >= defaultSoftChunkBytes/2 {
				flush(lineNum - 1)
			}
			if len(cur) == 0 {
				ctxLabel = hdr
			}
		}
		if len(cur) == 0 {
			startLine = lineNum
		}
		cur = append(cur, line)
		curBytes += len(line) + 1
		if curBytes >= defaultSoftChunkBytes && strings.TrimSpace(line) == "" {
			flush(lineNum)
		}
	}
	flush(len(lines))
	return chunks
}

func chunkParagraphs(text, filePath string) []memo.CtxChunk {
	lines := strings.Split(text, "\n")
	var chunks []memo.CtxChunk
	var cur []string
	startLine, curBytes := 1, 0
	topic := ""
	flush := func(endLine int) {
		if len(cur) == 0 {
			return
		}
		chunks = append(chunks, memo.CtxChunk{
			StartLine: startLine, EndLine: endLine, Context: fallbackLabel(topic, fallbackLabel(filePath, "text")),
			Kind: "paragraph", Text: strings.Join(cur, "\n"),
		})
		cur, curBytes, topic = nil, 0, ""
	}
	for i, line := range lines {
		lineNum := i + 1
		trim := strings.TrimSpace(line)
		if topic == "" && trim != "" {
			topic = shortDeclHeader(trim)
		}
		if len(cur) == 0 {
			startLine = lineNum
		}
		cur = append(cur, line)
		curBytes += len(line) + 1
		if curBytes >= defaultSoftChunkBytes && trim == "" {
			flush(lineNum)
		}
	}
	flush(len(lines))
	return chunks
}
