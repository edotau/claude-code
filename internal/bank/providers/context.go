package providers

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
)

func estimateTokens(text string) int {
	return (len(text) + 3) / 4
}

func chunkDocument(doc memo.Document, size, overlap int) []memo.Document {
	content := strings.TrimSpace(doc.Content)
	if size <= 0 || len(content) <= size {
		doc.Content = content
		return []memo.Document{doc}
	}
	if overlap < 0 || overlap >= size {
		overlap = size / 5
	}
	step := size - overlap
	var chunks []memo.Document
	for start := 0; start < len(content); start += step {
		end := min(start+size, len(content))
		part := doc
		part.Content = content[start:end]
		part.ChunkIndex = len(chunks)
		chunks = append(chunks, part)
		if end == len(content) {
			break
		}
	}
	for i := range chunks {
		chunks[i].ChunkTotal = len(chunks)
		if doc.ID != "" && len(chunks) > 1 {
			chunks[i].ID = fmt.Sprintf("%s#%d", doc.ID, i)
		}
	}
	return chunks
}

func applyRecallLimits(req memo.RecallRequest, hits []memo.RecallHit) memo.RecallResult {
	res := memo.RecallResult{Request: req}
	limit := req.Limit
	if limit <= 0 {
		limit = 10
	}
	for _, h := range hits {
		if len(res.Hits) >= limit {
			res.Truncated = true
			break
		}
		size := len(h.Name) + len(h.Description) + len(h.Snippet)
		tok := estimateTokens(h.Name + h.Description + h.Snippet)
		if (req.MaxBytes > 0 && res.TotalBytes+size > req.MaxBytes) ||
			(req.MaxTokens > 0 && res.EstimatedTokens+tok > req.MaxTokens) {
			res.Truncated = true
			continue
		}
		res.Hits = append(res.Hits, h)
		res.TotalBytes += size
		res.EstimatedTokens += tok
	}
	return res
}

type ragBuilder struct {
	buf       strings.Builder
	sources   []string
	tokens    int
	maxTokens int
	withSrc   bool
}

func (rb *ragBuilder) add(line, src string) bool {
	t := estimateTokens(line)
	if rb.tokens+t > rb.maxTokens && rb.tokens > 0 {
		return false
	}
	if rb.buf.Len() > 0 {
		rb.buf.WriteByte('\n')
	}
	rb.buf.WriteString(line)
	rb.tokens += t
	if rb.withSrc && src != "" && !slices.Contains(rb.sources, src) {
		rb.sources = append(rb.sources, src)
	}
	return true
}

func assembleRAGContext(
	query string,
	personal []memo.RecallHit,
	knowledge []memo.KnowledgeHit,
	history []memo.ChatMessage,
	cfg memo.ContextConfig,
) memo.RAGContext {
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4000
	}
	rb := ragBuilder{maxTokens: maxTokens, withSrc: cfg.IncludeSources}
	for _, h := range knowledge {
		if !rb.add(fmt.Sprintf("[knowledge:%s] %s", h.DocumentID, strings.TrimSpace(h.Content)), h.Source) {
			break
		}
	}
	for _, h := range personal {
		if !rb.add(fmt.Sprintf("[memory:%s] %s", h.Name, strings.TrimSpace(h.Snippet)), h.Path) {
			break
		}
	}
	for _, m := range history {
		if !rb.add(fmt.Sprintf("[%s] %s", m.Role, strings.TrimSpace(m.Content)), "") {
			break
		}
	}
	return memo.RAGContext{
		Query: query, Personal: personal, Knowledge: knowledge, ChatHistory: history,
		ContextText: rb.buf.String(), Sources: rb.sources, TokenCount: rb.tokens, Timestamp: time.Now().UTC(),
	}
}
