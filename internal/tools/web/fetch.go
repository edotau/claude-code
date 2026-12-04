package web

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/edotau/claude-code/internal/platform/httpx"
)

// DefaultMaxBytes caps downloaded HTTP page bodies to 2 MiB when maxBytes is non-positive.
const DefaultMaxBytes int64 = 2 << 20

const defaultFetchTimeout = 30 * time.Second

// Page holds the normalized content and metadata fetched from an HTTP or HTTPS URL.
type Page struct {
	URL         string `json:"url"`
	StatusCode  int    `json:"status_code"`
	ContentType string `json:"content_type,omitempty"`
	Title       string `json:"title,omitempty"`
	Content     string `json:"content"`
	Truncated   bool   `json:"truncated,omitempty"`
}

// Fetch downloads a web page with a size cap, validates its content type, and strips HTML tags when needed.
func Fetch(ctx context.Context, client *http.Client, rawURL string, maxBytes int64) (Page, error) {
	parsed, err := validateFetchURL(rawURL)
	if err != nil {
		return Page{}, err
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if client == nil {
		client = httpx.NewClient(httpx.Options{Timeout: defaultFetchTimeout})
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return Page{}, errors.New("build fetch request: invalid endpoint")
	}
	req.Header.Set("Accept", "text/html, text/plain, application/xhtml+xml, application/json;q=0.9, */*;q=0.1")

	resp, err := httpx.WithSameOriginRedirects(client).Do(req)
	if err != nil {
		return Page{}, fmt.Errorf("fetch request: %w", httpx.SafeError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	return readFetchedPage(resp, parsed.String(), maxBytes)
}

func validateFetchURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("fetch url cannot be empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, errors.New("parse fetch URL: invalid endpoint")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return nil, errors.New("fetch URL requires http or https host")
	}
	return parsed, nil
}

func readFetchedPage(resp *http.Response, fallbackURL string, maxBytes int64) (Page, error) {
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return Page{StatusCode: resp.StatusCode}, fmt.Errorf("fetch returned status %d", resp.StatusCode)
	}
	mediaType, err := parseAllowedContentType(resp.Header.Get("Content-Type"))
	if err != nil {
		return Page{StatusCode: resp.StatusCode, ContentType: mediaType}, err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return Page{}, fmt.Errorf("read response body: %w", httpx.SafeError(err))
	}
	truncated := int64(len(raw)) > maxBytes
	if truncated {
		raw = raw[:maxBytes]
	}
	bodyText := string(raw)
	var title string
	content := strings.TrimSpace(bodyText)
	if isHTMLContent(mediaType, bodyText) {
		title = extractHTMLTitle(bodyText)
		content = StripHTML(bodyText)
	}
	finalURL := fallbackURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	return Page{
		URL:         finalURL,
		StatusCode:  resp.StatusCode,
		ContentType: mediaType,
		Title:       title,
		Content:     content,
		Truncated:   truncated,
	}, nil
}

func parseAllowedContentType(header string) (string, error) {
	trimmed := strings.TrimSpace(header)
	if trimmed == "" {
		return "", nil
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		mediaType, _, _ = strings.Cut(trimmed, ";")
		mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	}
	if isAllowedMediaType(mediaType) {
		return mediaType, nil
	}
	return mediaType, errors.New("unsupported response content type")
}

func isAllowedMediaType(mediaType string) bool {
	if mediaType == "" || strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/json", "application/xml", "application/xhtml+xml", "application/javascript", "application/x-javascript":
		return true
	}
	return strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")
}

func isHTMLContent(mediaType, body string) bool {
	if mediaType == "text/html" || mediaType == "application/xhtml+xml" {
		return true
	}
	if mediaType != "" {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(body[:min(len(body), 512)]))
	return strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html")
}

func extractHTMLTitle(input string) string {
	lower := strings.ToLower(input)
	start := strings.Index(lower, "<title")
	if start < 0 {
		return ""
	}
	gt := strings.IndexByte(lower[start:], '>')
	if gt < 0 {
		return ""
	}
	contentStart := start + gt + 1
	end := strings.Index(lower[contentStart:], "</title>")
	if end < 0 {
		return ""
	}
	return collapseInlineSpaces(html.UnescapeString(input[contentStart : contentStart+end]))
}

// StripHTML removes scripts, styles, comments, and markup tags, returning normalized plain text.
func StripHTML(input string) string {
	cleaned := removeSkippedElements(input)
	var b strings.Builder
	b.Grow(len(cleaned))
	inTag := false
	var tagBuf strings.Builder
	for i := 0; i < len(cleaned); i++ {
		ch := cleaned[i]
		if ch == '<' {
			inTag = true
			tagBuf.Reset()
			continue
		}
		if ch == '>' && inTag {
			inTag = false
			if isBlockTagName(extractTagName(tagBuf.String())) {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
			continue
		}
		if inTag {
			tagBuf.WriteByte(ch)
		} else {
			b.WriteByte(ch)
		}
	}
	return normalizePlainText(html.UnescapeString(b.String()))
}

func removeSkippedElements(input string) string {
	out := removeSpanCaseInsensitive(input, "<!--", "-->")
	for _, tag := range []string{"script", "style", "noscript", "svg", "head"} {
		out = removeElementByTag(out, tag)
	}
	return out
}

func removeSpanCaseInsensitive(input, openMarker, closeMarker string) string {
	var b strings.Builder
	rest := input
	for {
		lower := strings.ToLower(rest)
		idx := strings.Index(lower, openMarker)
		if idx < 0 {
			b.WriteString(rest)
			return b.String()
		}
		b.WriteString(rest[:idx])
		afterOpen := rest[idx+len(openMarker):]
		end := strings.Index(strings.ToLower(afterOpen), closeMarker)
		if end < 0 {
			return b.String()
		}
		rest = afterOpen[end+len(closeMarker):]
	}
}

func removeElementByTag(input, tag string) string {
	openPrefix := "<" + tag
	closeTag := "</" + tag + ">"
	var b strings.Builder
	rest := input
	for {
		lower := strings.ToLower(rest)
		idx := findOpeningTag(lower, openPrefix)
		if idx < 0 {
			b.WriteString(rest)
			return b.String()
		}
		b.WriteString(rest[:idx])
		afterOpen := rest[idx+len(openPrefix):]
		end := strings.Index(strings.ToLower(afterOpen), closeTag)
		if end < 0 {
			return b.String()
		}
		rest = afterOpen[end+len(closeTag):]
	}
}

func findOpeningTag(lower, openPrefix string) int {
	offset := 0
	for {
		idx := strings.Index(lower[offset:], openPrefix)
		if idx < 0 {
			return -1
		}
		pos := offset + idx
		after := pos + len(openPrefix)
		if after >= len(lower) || isTagDelimiter(lower[after]) {
			return pos
		}
		offset = after
	}
}

func isTagDelimiter(ch byte) bool {
	return ch == '>' || ch == '/' || ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}

func extractTagName(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "/")
	s = strings.TrimSpace(s)
	for i := 0; i < len(s); i++ {
		if isTagDelimiter(s[i]) {
			return strings.ToLower(s[:i])
		}
	}
	return strings.ToLower(s)
}

func isBlockTagName(name string) bool {
	switch name {
	case "p", "div", "br", "hr", "li", "ul", "ol", "tr", "td", "th", "table",
		"section", "article", "header", "footer", "nav", "main", "aside",
		"blockquote", "pre", "h1", "h2", "h3", "h4", "h5", "h6":
		return true
	}
	return false
}

func normalizePlainText(input string) string {
	lines := strings.Split(strings.ReplaceAll(input, "\r\n", "\n"), "\n")
	var out []string
	blank := false
	for _, line := range lines {
		clean := collapseInlineSpaces(line)
		if clean == "" {
			if len(out) > 0 && !blank {
				out = append(out, "")
				blank = true
			}
			continue
		}
		out = append(out, clean)
		blank = false
	}
	if len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

func collapseInlineSpaces(s string) string {
	var b strings.Builder
	inSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			inSpace = true
			continue
		}
		if inSpace && b.Len() > 0 {
			b.WriteByte(' ')
		}
		inSpace = false
		b.WriteRune(r)
	}
	return b.String()
}
