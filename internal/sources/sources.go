// Package sources separates a Grok answer from its cited sources and
// normalizes heterogeneous upstream citation formats into one consistent
// list. grok2api emits citations in several shapes depending on version and
// model: a trailing "## Sources" heading block, a <details> block, a function
// call like sources([...]), a tail block of bare link lines, inline
// [[N]](url) markers scattered through the body, or, failing all of those,
// ordinary [text](url) Markdown links inside the body.
//
// Split tries each strategy in priority order and returns the answer with the
// trailing sources block removed (inline citations and body links are kept in
// place, since they are part of the body's meaning) plus the extracted
// sources. This is a faithful Go port of GrokSearch's sources.py, kept
// transport-agnostic so the CLI and the MCP adapter share one extraction path.
package sources

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Source is a single cited reference. URL is always present; Title and
// Description are best-effort and may be empty.
type Source struct {
	Title       string `json:"title,omitempty"`
	URL         string `json:"url"`
	Description string `json:"description,omitempty"`
	// Origin 标注来源出处：空值表示来自 Grok 答案本身（正文内联引用 / 尾部列表 / 上游
	// url_citation 注解）；"tavily" / "firecrawl" 表示由 extra_sources 的参考检索补充。
	// 暴露它是为了让调用方与评测能区分"模型引用了什么"与"旁路检索补了什么"。
	Origin string `json:"origin,omitempty"`
}

var (
	urlPattern      = regexp.MustCompile(`(?i)https?://(?:[^\s<>"'` + "`" + `，。、；：！？》）】()]|\([^\s<>"'()]*\))+`)
	mdLinkPattern   = regexp.MustCompile(`(?i)(!?)\[([^\]\n]+)\]\((https?://(?:[^()\s]|\([^()\s]*\))+)(?:\s+"[^"\n]*")?\)`)
	codePattern     = regexp.MustCompile("(?s)```.*?(?:```|\\z)|~~~.*?(?:~~~|\\z)|``[^\n]*?``|`[^`\n]*`")
	detailsHeader   = regexp.MustCompile(`(?is)^<details\b[^>]*>\s*<summary[^>]*>([^<]+)</summary>`)
	detailsOpen     = regexp.MustCompile(`(?i)<details\b`)
	detailsEnd      = regexp.MustCompile(`(?i)</details>\s*$`)
	headingPattern  = regexp.MustCompile(`(?im)^(?:#{1,6}\s*)?(?:\*\*|__)?\s*(?:sources?|references?|citations?|信源|参考资料|参考|引用|来源列表|来源)\s*[:：]?\s*(?:\*\*|__)?(?:\s*[（(][^)\n]*[)）])?\s*[:：]?\s*$`)
	functionPattern = regexp.MustCompile(`(?im)(^|\n)\s*(sources|source|citations|citation|references|reference|citation_card|source_cards|source_card)\s*\(`)
	inlineCitation  = regexp.MustCompile(`(?i)\[\[(\d+)\]\]\((https?://(?:[^()\s]|\([^()\s]*\))+)\)`)
	// [web:0]、[post:3] 是上游给检索结果的编号，模型有时会把它写进来源列表。
	listPrefix    = regexp.MustCompile(`^\s*(?:[-*]|\d+\.|\[[a-z]+:\d+\])\s*`)
	trailingPunct = ".,;:!?"

	// 以下几项只服务于 isLinkOnlyLine 的整行判定，与上面的提取用正则分开维护：提取阶段
	// 要尽量多捞 URL，判定阶段却必须整行精确，二者宽松程度不同，不能共用一个模式。
	//
	// Markdown 链接 token：链接文本沿用 mdLinkPattern 的形态（不含 "]"），URL 内不允许
	// 空白，只允许一层成对括号（维基百科条目常见的 "_(programming_language)"）。
	mdLinkToken = `\[[^\]]+\]\(https?://(?:[^()\s]|\([^()\s]*\))+\)`
	// 裸 URL token 只接受 RFC 3986 的 ASCII URL 字符（不含引号）。故意不接受任何非 ASCII
	// 字符：中文正文紧贴在 URL 之后而没有空格时会终止 token，整行随之落入"非链接行"。
	// 权衡：宁可漏识别带原生 Unicode 路径的 IRI 列表，也不冒删除正文的风险。
	bareURLToken = `https?://[A-Za-z0-9\-._~:/?#\[\]@!$&()*+,;=%]+`
	// 整行判定：去掉列表前缀后，必须是一个或多个链接 token；token 之间只允许空白与
	// 中英文逗号、分号、顿号，行尾只允许空白与中英文句末标点。出现任何其它字符即为正文。
	linkOnlyLine = regexp.MustCompile(`^(?:` + mdLinkToken + `|` + bareURLToken + `)(?:[\s,;、，；]*(?:` + mdLinkToken + `|` + bareURLToken + `))*[\s.,;:!?。，、；：！？]*$`)
)

// Split separates the answer text from its cited sources. It returns the
// (possibly trimmed) answer and the extracted sources. When no sources are
// found it returns the original text and a nil slice.
func Split(text string) (string, []Source) {
	raw := strings.TrimSpace(text)
	if raw == "" {
		return "", nil
	}
	masked := maskCode(raw)
	for _, strategy := range []func(string) (string, []Source, bool){
		splitFunctionCall,
		splitHeading,
		splitDetailsBlock,
		splitTailLinkBlock,
	} {
		if answer, src, ok := strategy(masked); ok {
			if answer == "" {
				return raw, Merge(src, bodyLinks(masked))
			}
			return raw[:len(answer)], Merge(src, bodyLinks(answer))
		}
	}
	return raw, bodyLinks(masked)
}

// 提取和编号都按原始字节位置操作，不能把代码中的示例当成引用。
func maskCode(raw string) string {
	return codePattern.ReplaceAllStringFunc(raw, func(code string) string {
		if !strings.Contains(code, "://") {
			return code
		}
		return strings.Repeat("\x00", len(code))
	})
}

// NumberCitations 仅重写正文里的引用序号，同一网址连续出现时保留第一次的原始链接。
func NumberCitations(answer string, cited []Source) string {
	if len(cited) == 0 || !strings.Contains(answer, "[[") {
		return answer
	}
	index := make(map[string]int, len(cited))
	for i, src := range cited {
		index[URLKey(src.URL)] = i + 1
	}
	var out strings.Builder
	last, end := 0, 0
	for _, m := range citationSpans(answer) {
		n := index[URLKey(answer[m[4]:m[5]])]
		if n == 0 || (m[0] > 0 && answer[m[0]-1] == '!') {
			continue
		}
		if n != last || strings.Trim(answer[end:m[0]], " \t") != "" {
			out.WriteString(answer[end:m[2]])
			out.WriteString(strconv.Itoa(n))
			out.WriteString(answer[m[3]:m[1]])
		}
		last, end = n, m[1]
	}
	out.WriteString(answer[end:])
	return out.String()
}

// MarkUnknownCitations 把正文里不属于 known 的引用编号改成 ?，例如 [[?]](url)。这些链接不在来源
// 列表中，保留原编号会和列表里的另一个来源重号，让人以为结论有那个来源支持。
func MarkUnknownCitations(answer string, known []Source) string {
	listed := make(map[string]bool, len(known))
	for _, src := range known {
		listed[URLKey(src.URL)] = true
	}
	var out strings.Builder
	end := 0
	for _, m := range citationSpans(answer) {
		if !listed[URLKey(answer[m[4]:m[5]])] {
			out.WriteString(answer[end:m[2]])
			out.WriteString("?")
			end = m[3]
		}
	}
	out.WriteString(answer[end:])
	return out.String()
}

// citationSpans 返回正文里每个 [[n]](url) 的位置，忽略代码示例。
func citationSpans(answer string) [][]int {
	return inlineCitation.FindAllStringSubmatchIndex(maskCode(answer), -1)
}

// URLKey 只折叠协议和主机名大小写，路径、查询和片段仍用于区分引用。
func URLKey(raw string) string {
	if strings.ContainsAny(raw, "\\<>\"") || strings.ContainsFunc(raw, unicode.IsSpace) {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		!strings.ContainsFunc(u.Hostname(), func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return ""
	}
	if strings.HasSuffix(u.Host, ":") {
		return ""
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.ParseUint(p, 10, 16); err != nil || n == 0 {
			return ""
		}
	}
	u.Host = strings.ToLower(u.Host)
	return u.String()
}

// page 返回网址指向的页面。片段标识和末尾斜杠不代表新页面，模型引用时常常漏写或多写它们。
func page(raw string) string {
	base, _, _ := strings.Cut(URLKey(raw), "#")
	addr, params, hasParams := strings.Cut(base, "?")
	addr = strings.TrimSuffix(addr, "/")
	if hasParams {
		return addr + "?" + params
	}
	return addr
}

// KeepRetrieved 只保留指向 retrieved 中某个页面的引用，补上该页的标题和摘要，并返回去掉了几条。
func KeepRetrieved(cited, retrieved []Source) (kept []Source, dropped int) {
	pages := make(map[string]Source, len(retrieved))
	for _, r := range retrieved {
		pages[page(r.URL)] = r
	}
	for _, c := range cited {
		r, ok := pages[page(c.URL)]
		if !ok {
			dropped++
			continue
		}
		if c.Title == "" {
			c.Title = r.Title
		}
		if c.Description == "" {
			c.Description = r.Description
		}
		kept = append(kept, c)
	}
	return kept, dropped
}

// OnlyInputLinks 判断答案是否仅复述问题中的页面地址。
func OnlyInputLinks(query string, cited []Source) bool {
	if len(cited) == 0 || !strings.Contains(query, "://") {
		return false
	}
	input := make(map[string]bool)
	for _, raw := range extractUniqueURLs(query) {
		input[page(raw)] = true
	}
	for _, s := range cited {
		if !input[page(s.URL)] {
			return false
		}
	}
	return true
}

// Merge concatenates multiple source lists, deduplicating by URL while
// preserving first-seen order. 重复 URL 的后到项若带有 Title / Description 而先到项
// 缺失，则回填到先到项：内联引用只有 URL，标题往往来自后面的注解或尾部列表。
func Merge(lists ...[]Source) []Source {
	seen := make(map[string]int)
	var merged []Source
	for _, list := range lists {
		for _, item := range list {
			url := strings.TrimSpace(item.URL)
			key := URLKey(url)
			if key == "" {
				continue
			}
			if idx, dup := seen[key]; dup {
				if merged[idx].Title == "" && strings.TrimSpace(item.Title) != "" {
					merged[idx].Title = strings.TrimSpace(item.Title)
				}
				if merged[idx].Description == "" && strings.TrimSpace(item.Description) != "" {
					merged[idx].Description = strings.TrimSpace(item.Description)
				}
				continue
			}
			seen[key] = len(merged)
			item.URL = url
			merged = append(merged, item)
		}
	}
	return merged
}

// splitFunctionCall handles a trailing sources(...) / citations(...) call.
func splitFunctionCall(text string) (string, []Source, bool) {
	matches := functionPattern.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return "", nil, false
	}
	// Walk matches from the end: the sources call is expected to be the tail.
	for i := len(matches) - 1; i >= 0; i-- {
		openParen := matches[i][1] - 1 // functionPattern ends with "("
		closeParen, args, ok := balancedCallAtEnd(text, openParen)
		if !ok {
			continue
		}
		_ = closeParen
		src := Merge(parseSourcesPayload(args))
		if len(src) == 0 {
			continue
		}
		// The function-name token starts after the leading (^|\n); trim any
		// trailing newline captured by the group.
		answer := strings.TrimRight(text[:matches[i][0]], "\n")
		answer = strings.TrimRight(answer, " \t")
		return answer, src, true
	}
	return "", nil, false
}

// balancedCallAtEnd scans from an opening paren to its matching close paren,
// honoring quoted strings. It only succeeds when the close paren is the last
// non-space content in text (i.e. the call sits at the very end).
func balancedCallAtEnd(text string, openParen int) (int, string, bool) {
	if openParen < 0 || openParen >= len(text) || text[openParen] != '(' {
		return 0, "", false
	}
	depth := 1
	var inString byte // 0 when not in a string, else the quote char
	escape := false
	for idx := openParen + 1; idx < len(text); idx++ {
		ch := text[idx]
		if inString != 0 {
			if escape {
				escape = false
				continue
			}
			if ch == '\\' {
				escape = true
				continue
			}
			if ch == inString {
				inString = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			inString = ch
			continue
		}
		if ch == '(' {
			depth++
			continue
		}
		if ch == ')' {
			depth--
			if depth == 0 {
				if strings.TrimSpace(text[idx+1:]) != "" {
					return 0, "", false
				}
				return idx, text[openParen+1 : idx], true
			}
		}
	}
	return 0, "", false
}

// splitHeading handles a trailing "## Sources" / "参考资料" heading block.
func splitHeading(text string) (string, []Source, bool) {
	matches := headingPattern.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return "", nil, false
	}
	for i := len(matches) - 1; i >= 0; i-- {
		start, end := matches[i][0], matches[i][1]
		if !onlyLinks(text[end:]) {
			continue
		}
		src := extractSourcesFromText(text[end:])
		if len(src) == 0 {
			continue
		}
		answer := strings.TrimRight(text[:start], " \t\r\n")
		return answer, src, true
	}
	return "", nil, false
}

// splitDetailsBlock handles a trailing <details>...</details> block.
func splitDetailsBlock(text string) (string, []Source, bool) {
	end := detailsEnd.FindStringIndex(text)
	if end == nil {
		return "", nil, false
	}
	starts := detailsOpen.FindAllStringIndex(text[:end[0]], -1)
	if len(starts) == 0 {
		return "", nil, false
	}
	openIdx := starts[len(starts)-1][0]
	block := text[openIdx:end[0]]
	header := detailsHeader.FindStringSubmatch(block)
	if header == nil || !headingPattern.MatchString(header[1]) || !onlyLinks(block[len(header[0]):]) {
		return "", nil, false
	}
	src := extractSourcesFromText(block[len(header[0]):])
	if len(src) < 2 {
		return "", nil, false
	}
	answer := strings.TrimRight(text[:openIdx], " \t\r\n")
	return answer, src, true
}

// splitTailLinkBlock handles a trailing run of >=2 link-only lines.
func splitTailLinkBlock(text string) (string, []Source, bool) {
	lines := strings.Split(text, "\n")
	if len(lines) == 0 {
		return "", nil, false
	}
	idx := len(lines) - 1
	for idx >= 0 && strings.TrimSpace(lines[idx]) == "" {
		idx--
	}
	if idx < 0 {
		return "", nil, false
	}
	tailEnd := idx
	linkCount := 0
	for idx >= 0 {
		line := strings.TrimSpace(lines[idx])
		if line == "" {
			idx--
			continue
		}
		if !isLinkOnlyLine(line) {
			break
		}
		linkCount++
		idx--
	}
	tailStart := idx + 1
	if linkCount < 2 {
		return "", nil, false
	}
	block := strings.Join(lines[tailStart:tailEnd+1], "\n")
	src := extractSourcesFromText(block)
	if len(src) == 0 {
		return "", nil, false
	}
	answer := strings.TrimRight(strings.Join(lines[:tailStart], "\n"), " \t\r\n")
	return answer, src, true
}

func bodyLinks(text string) []Source {
	var src []Source
	for _, m := range inlineCitation.FindAllStringSubmatchIndex(text, -1) {
		if m[0] == 0 || text[m[0]-1] != '!' {
			src = append(src, Source{URL: text[m[4]:m[5]]})
		}
	}
	return Merge(src, extractMarkdownLinks(text))
}

// 来源标题后的限制条件也属于正文。只有每一行都能由来源列表表示时才删除该段。
func onlyLinks(block string) bool {
	for _, line := range strings.Split(block, "\n") {
		if strings.TrimSpace(line) != "" && !isLinkOnlyLine(line) {
			return false
		}
	}
	return true
}

// isLinkOnlyLine 判定一行是否只由链接组成。必须整行匹配而不是"行中含有链接即算"：
// 正文句子常以引用链接收尾（"……尚未获官方确认。[官方公告](url)"），若按含有链接判定，
// splitTailLinkBlock 会把这些带限制条件的正文当成来源列表整段删掉。
func isLinkOnlyLine(line string) bool {
	if !linkOnlyLine.MatchString(strings.TrimSpace(listPrefix.ReplaceAllString(line, ""))) {
		return false
	}
	for _, raw := range extractUniqueURLs(line) {
		if URLKey(raw) == "" {
			return false
		}
	}
	return true
}

// parseSourcesPayload parses the args of a sources(...) call. It tries JSON
// first (the common grok2api shape) and falls back to scraping URLs/markdown
// links out of the raw text. Python tuple/single-quote literals that are not
// valid JSON degrade to text extraction.
func parseSourcesPayload(payload string) []Source {
	payload = strings.TrimRight(strings.TrimSpace(payload), ";")
	if payload == "" {
		return nil
	}
	var data any
	if err := json.Unmarshal([]byte(payload), &data); err == nil {
		if src := normalizeSources(data); len(src) > 0 {
			return src
		}
	}
	return extractSourcesFromText(payload)
}

// normalizeSources coerces a decoded JSON value into a source list. It accepts
// a list of strings, [title, url] pairs, or objects with url/href/link keys,
// and an object wrapper carrying a sources/citations/references/urls field.
func normalizeSources(data any) []Source {
	switch v := data.(type) {
	case map[string]any:
		for _, key := range []string{"sources", "citations", "references", "urls"} {
			if inner, ok := v[key]; ok {
				return normalizeSources(inner)
			}
		}
		return normalizeSourceItems([]any{v})
	case []any:
		return normalizeSourceItems(v)
	default:
		return normalizeSourceItems([]any{v})
	}
}

func normalizeSourceItems(items []any) []Source {
	seen := make(map[string]struct{})
	var out []Source
	add := func(s Source) {
		url := strings.TrimSpace(s.URL)
		if URLKey(url) == "" {
			return
		}
		if _, dup := seen[url]; dup {
			return
		}
		seen[url] = struct{}{}
		s.URL = url
		out = append(out, s)
	}
	for _, item := range items {
		switch it := item.(type) {
		case string:
			for _, u := range extractUniqueURLs(it) {
				add(Source{URL: u})
			}
		case []any:
			if len(it) >= 2 {
				title, _ := it[0].(string)
				url, _ := it[1].(string)
				add(Source{Title: strings.TrimSpace(title), URL: url})
			}
		case map[string]any:
			add(sourceFromObject(it))
		}
	}
	return out
}

func sourceFromObject(obj map[string]any) Source {
	pick := func(keys ...string) string {
		for _, k := range keys {
			if val, ok := obj[k].(string); ok && strings.TrimSpace(val) != "" {
				return strings.TrimSpace(val)
			}
		}
		return ""
	}
	return Source{
		URL:         pick("url", "href", "link"),
		Title:       pick("title", "name", "label"),
		Description: pick("description", "snippet", "content"),
	}
}

// extractMarkdownLinks 按出现顺序收集 [文本](url) 链接并按 URL 去重，链接文本作为
// Title。单独抽出来是为了让来源块提取与正文链接兜底共用同一套匹配与去重规则，
// 避免两处对"什么算 Markdown 链接"各自演化。
func extractMarkdownLinks(text string) []Source {
	seen := make(map[string]struct{})
	var src []Source
	for _, m := range mdLinkPattern.FindAllStringSubmatch(text, -1) {
		url := m[3]
		if m[1] == "!" {
			continue
		}
		if _, dup := seen[url]; dup {
			continue
		}
		seen[url] = struct{}{}
		src = append(src, Source{Title: strings.TrimSpace(m[2]), URL: url})
	}
	return src
}

// extractSourcesFromText scrapes markdown links first (preserving titles),
// then any remaining bare URLs, deduplicating by URL.
func extractSourcesFromText(text string) []Source {
	src := extractMarkdownLinks(text)
	for _, url := range extractUniqueURLs(mdLinkPattern.ReplaceAllString(text, " ")) {
		src = append(src, Source{URL: url})
	}
	return Merge(src)
}

func extractUniqueURLs(text string) []string {
	seen := make(map[string]struct{})
	var urls []string
	for _, m := range urlPattern.FindAllString(text, -1) {
		url := strings.TrimRight(m, trailingPunct)
		if url == "" {
			continue
		}
		if _, dup := seen[url]; dup {
			continue
		}
		seen[url] = struct{}{}
		urls = append(urls, url)
	}
	return urls
}
