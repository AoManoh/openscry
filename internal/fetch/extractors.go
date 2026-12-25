package fetch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// maxBasicHTTPRunes caps the basic-HTTP text preview, matching the Python
// baseline's 12000-char limit so last-resort output stays bounded.
const maxBasicHTTPRunes = 12000

// maxBasicHTTPBytes caps how much of a page body we read before stripping, a
// defensive bound against pathologically large documents.
const maxBasicHTTPBytes = 4 << 20 // 4 MiB

// tavilyExtract calls Tavily's /extract endpoint and returns the page's
// raw markdown content. Only invoked when a Tavily key is configured.
func (s *Service) tavilyExtract(ctx context.Context, target string) (string, error) {
	body, err := json.Marshal(map[string]any{"urls": []string{target}, "format": "markdown"})
	if err != nil {
		return "", fmt.Errorf("tavily marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tavilyURL+"/extract", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+s.tavilyKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("tavily status %d", resp.StatusCode)
	}
	var out struct {
		Results []struct {
			RawContent string `json:"raw_content"`
		} `json:"results"`
		FailedResults []struct {
			Error string `json:"error"`
		} `json:"failed_results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if len(out.Results) > 0 {
		return out.Results[0].RawContent, nil
	}
	// 单页抓取失败时 Tavily 仍返回 200，原因写在 failed_results 里。
	if len(out.FailedResults) > 0 && out.FailedResults[0].Error != "" {
		return "", errors.New(out.FailedResults[0].Error)
	}
	return "", nil
}

// firecrawlScrape calls Firecrawl's /scrape endpoint and returns markdown.
// Only invoked when a Firecrawl key is configured.
func (s *Service) firecrawlScrape(ctx context.Context, target string) (string, error) {
	// v2 默认返回两天内的缓存；maxAge 设为 0 才会重新抓取，拿到网页当前的内容。
	body, err := json.Marshal(map[string]any{"url": target, "formats": []string{"markdown"}, "maxAge": 0})
	if err != nil {
		return "", fmt.Errorf("firecrawl marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.firecrawlURL+"/scrape", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+s.firecrawlKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("firecrawl status %d", resp.StatusCode)
	}
	var out struct {
		Data struct {
			Markdown string `json:"markdown"`
			Metadata struct {
				StatusCode int `json:"statusCode"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	// 目标网页返回 404、403 等状态时，Firecrawl 仍报告抓取成功，正文是错误页，不能当成网页内容。
	switch code := out.Data.Metadata.StatusCode; {
	case code == http.StatusNotFound || code == http.StatusGone:
		return "", &pageGoneError{status: code}
	case code >= 400:
		return "", fmt.Errorf("target page returned HTTP %d", code)
	}
	return out.Data.Markdown, nil
}

// pageGoneError 表示抓取服务读到了网页的回答，回答是网页不存在。
type pageGoneError struct{ status int }

func (e *pageGoneError) Error() string { return fmt.Sprintf("target page returned HTTP %d", e.status) }

// basicHTTPFetch GETs the URL and renders it to bounded plain text. This is
// the always-available last-resort tier; it follows redirects (default
// http.Client behaviour) and reports the final URL in the output header.
func (s *Service) basicHTTPFetch(ctx context.Context, target string) (*Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "openscry-fetch/0.1")
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("http status %d", resp.StatusCode)
	}
	// The basic-HTTP tier renders HTML to text; refuse non-HTML bodies
	// (JSON, binary, PDF, ...) rather than emitting stripped garbage. An
	// empty/absent Content-Type is allowed (many sites omit it for HTML).
	mediaType := strings.ToLower(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	if mediaType != "" && mediaType != "application/xhtml+xml" && !strings.HasPrefix(mediaType, "text/") {
		return nil, fmt.Errorf("http content-type %q is not HTML/text", mediaType)
	}
	// 多读一个字节，区分恰好达到限制和实际截断。
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBasicHTTPBytes+1))
	if err != nil {
		return nil, err
	}
	partial := resp.StatusCode == http.StatusPartialContent || resp.Header.Get("Content-Range") != ""
	if len(raw) > maxBasicHTTPBytes {
		raw = raw[:maxBasicHTTPBytes]
		partial = true
	}
	finalURL := resp.Request.URL.String()
	text := strings.TrimSpace(string(raw))
	title := finalURL
	if mediaType == "" || mediaType == "text/html" || mediaType == "application/xhtml+xml" {
		if name := extractTitle(text); name != "" {
			title = name
		}
		text = stripHTMLToText(text)
	}
	if text == "" {
		return nil, fmt.Errorf("empty page")
	}
	if runes := []rune(text); len(runes) > maxBasicHTTPRunes {
		text = string(runes[:maxBasicHTTPRunes])
		partial = true
	}
	if runes := []rune(title); len(runes) > 256 {
		title = string(runes[:256]) + "…"
	}
	warning := "low-fidelity HTTP extraction; formatting or dynamic content may be missing"
	if partial {
		warning = "incomplete: basic HTTP returned only a preview, not the full page"
	}
	return &Result{Tier: "http", FetchedURL: finalURL, Warning: warning,
		Content: fmt.Sprintf("# %s\n\n来源：%s\n\n%s", title, finalURL, text)}, nil
}

// HTML-to-text helpers, ported from grok_search/server.py:_strip_html_to_text.
// Go's regexp (RE2) has no backreferences, so <script>/<style> are stripped
// with two separate patterns instead of the Python `</\1>` backreference.
var (
	reScript   = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script>`)
	reStyle    = regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style>`)
	reBlockEnd = regexp.MustCompile(`(?i)</(p|div|section|article|li|h[1-6]|tr)>`)
	reAnyTag   = regexp.MustCompile(`(?s)<[^>]+>`)
	reSpaces   = regexp.MustCompile(`[ \t]+`)
	reNewlines = regexp.MustCompile(`\n{3,}`)
	reTitle    = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
)

// stripHTMLToText reduces an HTML document to bounded plain text: drop
// script/style, turn block-closing tags into newlines, strip remaining tags,
// unescape entities, then collapse runs of spaces and blank lines.
func stripHTMLToText(page string) string {
	out := reScript.ReplaceAllString(page, " ")
	out = reStyle.ReplaceAllString(out, " ")
	out = reBlockEnd.ReplaceAllString(out, "\n")
	out = reAnyTag.ReplaceAllString(out, " ")
	out = html.UnescapeString(out)
	out = reSpaces.ReplaceAllString(out, " ")
	out = reNewlines.ReplaceAllString(out, "\n\n")
	return strings.TrimSpace(out)
}

// extractTitle returns the trimmed, unescaped <title> text, or "" if absent.
func extractTitle(page string) string {
	m := reTitle.FindStringSubmatch(page)
	if len(m) < 2 {
		return ""
	}
	return strings.TrimSpace(html.UnescapeString(m[1]))
}
