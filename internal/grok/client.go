// Package grok is a minimal client for grok2api's OpenAI-compatible
// /chat/completions endpoint. It exposes a single streaming primitive
// (Complete) shared by the search and web_fetch paths; the resilience layer
// (circuit breaker, retry budget, timeouts) wraps it in internal/search and
// internal/fetch. Failures are returned as a structured *Error and the model
// is never silently changed.
package grok

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Client talks to a grok2api OpenAI-compatible endpoint.
type Client struct {
	baseURL    string
	apiKey     string
	timeout    time.Duration
	httpClient *http.Client

	// sem is a global upstream-concurrency limiter shared across every
	// Complete call on this client (and thus across the search, batch and
	// fetch paths, which all share one client instance). nil means
	// unlimited — the historical behavior, preserved by NewClient so tests
	// and any non-production caller are unaffected. A buffered channel is
	// used (not x/sync/semaphore) to honor the zero-dependency constraint
	// while staying context-aware on acquire. Ping deliberately bypasses it
	// so a saturated upstream still answers liveness/readiness checks.
	sem chan struct{}
	// batchSem 让批量和后台请求最多占用 maxConcurrent-1 个名额，始终给单次查询留一个。
	// 上限为 1 时无法预留，保持为 nil。
	batchSem chan struct{}

	// mustThink 记录拒绝 NoReasoning 的模型，避免每次都先被拒绝一次。
	mustThink sync.Map
}

// NewClient constructs a Client with no upstream-concurrency limit. baseURL
// should include the version prefix (e.g. https://host/v1). timeout is applied
// defensively when the caller's context carries no deadline.
func NewClient(baseURL, apiKey string, timeout time.Duration) *Client {
	return NewClientWithLimit(baseURL, apiKey, timeout, 0)
}

// NewClientWithLimit is NewClient plus a global upstream-concurrency cap:
// maxConcurrent bounds how many Complete calls may be in flight against
// grok2api at once, across every consumer sharing this client. maxConcurrent
// <= 0 disables the limiter (unlimited, identical to NewClient). Production
// paths wire this from GROK_UPSTREAM_CONCURRENCY so a request flood (or a
// web_search_batch fan-out) cannot amplify into unbounded simultaneous
// upstream calls regardless of transport.
func NewClientWithLimit(baseURL, apiKey string, timeout time.Duration, maxConcurrent int) *Client {
	c := &Client{
		baseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:     apiKey,
		timeout:    timeout,
		httpClient: &http.Client{Transport: singleSend{http.DefaultTransport}},
	}
	if maxConcurrent > 0 {
		c.sem = make(chan struct{}, maxConcurrent)
	}
	if maxConcurrent > 1 {
		c.batchSem = make(chan struct{}, maxConcurrent-1)
	}
	return c
}

// singleSend 让传输层对每个请求最多写出一次请求体。上游中断 HTTP/2 流或连接时，标准库会用 GetBody
// 重新取得请求体并自行重发，调用方看不到次数，有的情形没有间隔，一直持续到超时。生成按次计费，因此
// 去掉 GetBody，由 classifyTransportError 判断能否再发。
// 改的是交给传输层的副本，307/308 重定向仍由 http.Client 用原请求的 GetBody 处理。
type singleSend struct{ next http.RoundTripper }

func (t singleSend) RoundTrip(req *http.Request) (*http.Response, error) {
	once := req.WithContext(req.Context())
	once.GetBody = nil
	return t.next.RoundTrip(once)
}

type batchKey struct{}

// WithBatch 标记 ctx 中的请求来自批量检索或后台任务。它们一次会发出许多请求，不能占用留给
// 单次查询的上游名额（见 acquire）。
func WithBatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, batchKey{}, true)
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// hostedTool 是 OpenAI/xAI 风格的托管（服务端）工具声明，例如
// {"type":"web_search"}、{"type":"x_search"}。openscry 只声明类型，细粒度参数
// （enable_image_understanding 等）由上游按默认值规范化。
type hostedTool struct {
	Type string `json:"type"`
	// FromDate 只用于 x_search，格式为 YYYY-MM-DD，见 XSearchFrom。
	FromDate string `json:"from_date,omitempty"`
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Stream   bool          `json:"stream"`
	// Tools / ToolChoice 仅在调用方声明了托管工具时出现（omitempty），
	// 未声明时请求形态与历史版本逐字节一致。
	Tools      []hostedTool `json:"tools,omitempty"`
	ToolChoice string       `json:"tool_choice,omitempty"`
	// ReasoningEffort 见 NoReasoning。不设置时由上游决定。
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// Option 调整单次请求，不传时请求形状不变。
type Option func(*chatRequest)

// XSearchFrom 让 x_search 只返回 day 当天（UTC）零点以后的帖子，由上游强制执行。
// 没有声明 x_search 时不起作用；web_search 没有对应的参数。
func XSearchFrom(day time.Time) Option {
	return func(r *chatRequest) {
		for i := range r.Tools {
			if r.Tools[i].Type == "x_search" {
				r.Tools[i].FromDate = day.UTC().Format(time.DateOnly)
			}
		}
	}
}

const noReasoning = "none"

// NoReasoning 让模型不经思考直接执行，用于照抄检索结果这类任务。grok-4.3 默认会先思考，还会改写检索式、
// 多搜几次；关闭后一次 X 检索从 10 秒左右降到 3 秒，结果相同。只有部分模型支持，见 CompleteDetailed。
func NoReasoning() Option {
	return func(r *chatRequest) { r.ReasoningEffort = noReasoning }
}

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
			// Annotations 是 grok2api 在启用托管搜索后随正文下发的 url_citation
			// 增量；即使模型正文里没有写 [[n]](url) 标记，仍可提取上游列出的链接。
			Annotations []struct {
				Citation
				Nested *Citation `json:"url_citation"`
			} `json:"annotations"`
		} `json:"delta"`
		// FinishReason 是上游对本次生成为何结束的声明：stop / end_turn 为自然结束，
		// length 为达到输出 token 上限，content_filter 为内容被过滤。用指针区分
		// "字段缺失或 null"（非末尾块的常态）与"给出了空串"，只有非空值才参与判定。
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	// num_server_side_tools_used 是 xAI/grok2api
	// 的扩展字段，记录本次请求服务端执行了多少次托管工具调用（web_search 等）。
	// cost_in_usd_ticks 是本次请求的费用，单位为 1e-10 美元。
	Usage *struct {
		NumServerSideToolsUsed *int  `json:"num_server_side_tools_used"`
		CostInUSDTicks         int64 `json:"cost_in_usd_ticks"`
	} `json:"usage"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Citation 是流中下发的一条 url_citation 注解（OpenAI Responses 风格）。
type Citation struct {
	Type  string `json:"type"`
	URL   string `json:"url"`
	Title string `json:"title"`
}

// CompletionState 是对一次流式响应完整性的判定。它回答的是"上游是否确认这段正文
// 是完整答案"，与正文是否为空无关（空正文仍是 CodeEmpty 错误）。
type CompletionState string

const (
	// StateComplete 表示收到 [DONE] 且没有异常结束原因；搜索还要求显式的正常结束原因。
	StateComplete CompletionState = "complete"
	// StateTruncated：finish_reason 为 length，模型达到输出 token 上限，正文尾部缺失。
	StateTruncated CompletionState = "truncated"
	// StateFiltered：finish_reason 为 content_filter，部分输出被上游过滤掉。
	StateFiltered CompletionState = "filtered"
	// StateUnconfirmed 表示缺少 [DONE] 或出现未知的结束原因。
	StateUnconfirmed CompletionState = "unconfirmed"
)

// Completion 是一次流式补全的完整结果：除累积正文外，还带回服务端工具调用
// 计数与 url_citation 注解，供搜索层判断"检索是否真的发生"并补齐来源；以及
// 流完整性判定，供调用方决定残缺正文是披露还是拒绝。
type Completion struct {
	Content string
	// ServerToolCalls 是 usage.num_server_side_tools_used；ServerToolCallsKnown
	// 为 false 表示上游没有给出该字段（例如 Grok Web 路由或旧版网关）。
	ServerToolCalls      int
	ServerToolCallsKnown bool
	// CostUSD 是上游报告的费用，0 表示没有报告。
	CostUSD float64
	// Citations 是按出现顺序收集、按 URL 去重的 url_citation 注解。
	Citations []Citation
	// FinishReason 保留首次异常原因，否则记录最后的正常原因。调用方须检查 State。
	State        CompletionState
	FinishReason string
	Detail       string
	// RequestID 是本次请求的 X-Request-ID，响应不完整时由调用方写进错误。
	RequestID string
}

// Complete performs a streaming chat/completions call with the given system
// prompt and user content, returning the accumulated assistant content. It
// is the shared primitive behind both the search path (SearchPrompt) and the
// Grok-assisted fetch path (FetchPrompt). Any failure is returned as a
// structured *Error; the model is never silently changed.
func (c *Client) Complete(ctx context.Context, model, systemPrompt, userContent string) (string, error) {
	return c.CompleteWithTools(ctx, model, systemPrompt, userContent, nil)
}

// CompleteWithTools 与 Complete 相同，但会在请求中声明给定的托管工具类型
// （tools:[{"type":...}] 与 tool_choice:"auto"）。搜索路径用它让上游模型
// 真正执行 web_search / x_search；tools 为空时退化为 Complete 的历史请求形态。
// 上游不支持的工具类型会以 HTTP 4xx 返回并被 classifyStatusError 原样透出，
// openscry 不做任何静默剔除。
func (c *Client) CompleteWithTools(ctx context.Context, model, systemPrompt, userContent string, tools []string) (string, error) {
	res, err := c.CompleteDetailed(ctx, model, systemPrompt, userContent, tools)
	if err != nil {
		return "", err
	}
	if res.State != StateComplete {
		return "", &Error{Code: CodeIncomplete, Message: res.Detail, Sent: true, RequestID: res.RequestID}
	}
	return res.Content, nil
}

// CompleteDetailed 是 CompleteWithTools 的完整版本：除正文外返回服务端工具
// 调用计数、url_citation 注解与流完整性判定。搜索、抓取和规划分别按 State 处理异常。
//
// 不支持关闭思考的模型会以 400 拒绝请求。这时还没有开始生成，去掉该参数再发一次不会重复计费。
func (c *Client) CompleteDetailed(ctx context.Context, model, systemPrompt, userContent string, tools []string, opts ...Option) (*Completion, error) {
	if _, ok := ctx.Deadline(); !ok && c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}

	body := chatRequest{
		Model: model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userContent},
		},
		Stream: true,
	}
	for _, name := range tools {
		if name = strings.TrimSpace(name); name != "" {
			body.Tools = append(body.Tools, hostedTool{Type: name})
		}
	}
	if len(body.Tools) > 0 {
		body.ToolChoice = "auto"
	}
	for _, opt := range opts {
		opt(&body)
	}
	if _, ok := c.mustThink.Load(model); ok && body.ReasoningEffort == noReasoning {
		body.ReasoningEffort = ""
	}
	res, err := c.complete(ctx, body)
	if ge, ok := AsError(err); ok && ge.Status == http.StatusBadRequest && body.ReasoningEffort == noReasoning {
		body.ReasoningEffort = ""
		if res, err = c.complete(ctx, body); err == nil {
			c.mustThink.Store(model, true)
		}
	}
	return res, err
}

// complete 发出一次请求并读完响应。
func (c *Client) complete(ctx context.Context, body chatRequest) (_ *Completion, retErr error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, &Error{Code: CodeDecode, Message: fmt.Sprintf("marshal request: %v", err)}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return nil, &Error{Code: CodeConnect, Message: fmt.Sprintf("build request: %v", err)}
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")

	requestID := newRequestID()
	if requestID != "" {
		req.Header.Set("X-Request-ID", requestID)
	}
	// 请求头开始写出后，上游就可能已经受理并计费；此后的失败都不能自动重发。
	var sent atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteHeaders: func() { sent.Store(true) },
		WroteRequest: func(httptrace.WroteRequestInfo) { sent.Store(true) },
	}))
	defer func() {
		if ge, ok := AsError(retErr); ok && sent.Load() {
			ge.Sent, ge.RequestID = true, requestID
		}
	}()

	// Bound concurrent upstream calls (no-op when the limiter is disabled).
	// The slot is held for the whole streaming exchange — Do plus parseSSE —
	// because a streaming response keeps the upstream connection busy until
	// the stream is fully consumed, so that is the true unit of upstream load.
	release, err := c.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if notProcessed(err) {
			sent.Store(false)
		}
		return nil, classifyTransportError(ctx, err, sent.Load())
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, classifyStatusError(resp.StatusCode, string(body), resp.Header.Get("Retry-After"))
	}

	res, err := parseSSE(ctx, resp.Body)
	if err != nil {
		return nil, err
	}
	res.RequestID = requestID
	res.Content = strings.TrimSpace(res.Content)
	if res.Content == "" {
		// 空答案也是一次已经计费的生成，再发一次要重新付费，由调用方决定。
		return nil, &Error{Code: CodeEmpty, Message: "upstream returned empty content", CostUSD: res.CostUSD}
	}
	return res, nil
}

// Ping checks upstream reachability with a lightweight GET {base}/models. It
// tests the network path, not endpoint correctness: any HTTP response (even a
// 404) means the server is reachable and returns nil; only a transport-level
// failure (DNS, connection refused, timeout) is reported as an error. It is
// used by the HTTP /ready endpoint and the get_config_info diagnostic, neither
// of which should depend on grok2api exposing a specific /models contract.
func (c *Client) Ping(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok && c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/models", nil)
	if err != nil {
		return &Error{Code: CodeConnect, Message: fmt.Sprintf("build request: %v", err)}
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return classifyTransportError(ctx, err, false)
	}
	_ = resp.Body.Close()
	return nil
}

// parseSSE 跳过注释和空心跳。损坏的数据帧可能包含正文，不能跳过后再报告成功。
func parseSSE(ctx context.Context, body io.Reader) (*Completion, error) {
	reader := bufio.NewReader(body)
	var sb strings.Builder
	res := &Completion{}
	seen := make(map[string]struct{})
	finishReason := ""
	finish := func(gotDone bool) *Completion {
		res.Content = sb.String()
		res.FinishReason = finishReason
		res.State, res.Detail = resolveCompletion(gotDone, finishReason)
		return res
	}
	for {
		line, readErr := reader.ReadString('\n')
		if trimmed := strings.TrimRight(line, "\r\n"); strings.HasPrefix(trimmed, "data:") {
			data := strings.TrimSpace(trimmed[len("data:"):])
			switch {
			case data == "" || data == "[DONE]":
				if data == "[DONE]" {
					return finish(true), nil
				}
			default:
				var chunk streamChunk
				if json.Unmarshal([]byte(data), &chunk) != nil {
					return nil, &Error{Code: CodeDecode, Message: "invalid upstream stream frame"}
				}
				if chunk.Error != nil {
					return nil, &Error{Code: CodeUpstreamStatus, Message: strings.TrimSpace("upstream stream error: " + chunk.Error.Code + " " + chunk.Error.Message)}
				}
				if chunk.Choices == nil && chunk.Usage == nil {
					return nil, &Error{Code: CodeDecode, Message: "unknown upstream stream frame"}
				}
				for _, ch := range chunk.Choices {
					sb.WriteString(ch.Delta.Content)
					// 后续 stop 不能掩盖已发生的截断或过滤。
					if ch.FinishReason != nil && (finishReason == "" || finishReason == "stop" || finishReason == "end_turn") {
						if fr := strings.ToLower(strings.TrimSpace(*ch.FinishReason)); fr != "" {
							finishReason = fr
						}
					}
					for _, a := range ch.Delta.Annotations {
						if a.Type != "" && a.Type != "url_citation" {
							continue
						}
						citation := a.Citation
						if a.Nested != nil {
							citation = *a.Nested
						}
						url := strings.TrimSpace(citation.URL)
						if url == "" || (citation.Type != "" && citation.Type != "url_citation") {
							continue
						}
						if _, dup := seen[url]; dup {
							continue
						}
						seen[url] = struct{}{}
						res.Citations = append(res.Citations, Citation{Type: "url_citation", URL: url, Title: strings.Join(strings.Fields(citation.Title), " ")})
					}
				}
				if chunk.Usage != nil && chunk.Usage.NumServerSideToolsUsed != nil {
					// 多个用量帧报告累计值，后续占位零值不应覆盖已有计数。
					if n := *chunk.Usage.NumServerSideToolsUsed; n >= 0 && n >= res.ServerToolCalls {
						res.ServerToolCalls = n
						res.ServerToolCallsKnown = true
					}
				}
				if chunk.Usage != nil && chunk.Usage.CostInUSDTicks > 0 {
					res.CostUSD = float64(chunk.Usage.CostInUSDTicks) / 1e10
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return finish(false), nil
			}
			if sb.Len() > 0 && ctx.Err() == nil {
				return nil, &Error{Code: CodeIncomplete, Message: "stream interrupted before [DONE]"}
			}
			return nil, classifyTransportError(ctx, readErr, true)
		}
	}
}

// 即使已收到 stop，后续用量和引用仍可能在传输中丢失。
func resolveCompletion(gotDone bool, finishReason string) (CompletionState, string) {
	switch finishReason {
	case "stop", "end_turn":
		if !gotDone {
			return StateUnconfirmed, "stream ended before [DONE] after finish_reason=" + finishReason
		}
		return StateComplete, ""
	case "length":
		return StateTruncated, "finish_reason=length: the model hit its output token limit, the tail of the answer is missing"
	case "content_filter":
		return StateFiltered, "finish_reason=content_filter: part of the output was removed by the upstream content filter"
	case "":
		if gotDone {
			return StateComplete, ""
		}
		return StateUnconfirmed, "stream ended before the [DONE] terminator and no finish_reason was reported"
	default:
		if gotDone {
			return StateUnconfirmed, fmt.Sprintf("unknown finish_reason %q", finishReason)
		}
		return StateUnconfirmed, fmt.Sprintf("unknown finish_reason %q and the stream ended before the [DONE] terminator", finishReason)
	}
}

// acquire takes one upstream-concurrency slot, blocking until a slot is free
// or ctx is done. It returns a release function (always safe to call) and a
// nil error on success. When the limiter is disabled (sem == nil) it is a
// no-op. On ctx expiry it returns a structured *Error classified so a local
// saturation never trips the breaker (see classifyAcquireError).
func (c *Client) acquire(ctx context.Context) (release func(), err error) {
	if c.sem == nil {
		return func() {}, nil
	}
	freeBatch := func() {}
	if c.batchSem != nil && ctx.Value(batchKey{}) != nil {
		select {
		case c.batchSem <- struct{}{}:
			freeBatch = func() { <-c.batchSem }
		case <-ctx.Done():
			return nil, classifyAcquireError(ctx)
		}
	}
	select {
	case c.sem <- struct{}{}:
		// 先归还总名额再归还批量名额，批量请求占用的总名额任何时刻都不超过上限减一。
		return func() { <-c.sem; freeBatch() }, nil
	case <-ctx.Done():
		freeBatch()
		return nil, classifyAcquireError(ctx)
	}
}

// classifyAcquireError maps a context cancellation that occurred while waiting
// for an upstream slot. A deadline expiry becomes CodeOverloaded (a LOCAL
// condition: we were saturated past the deadline) which is deliberately NOT a
// breaker failure and NOT retryable — the upstream may be perfectly healthy.
// An explicit cancellation becomes CodeCanceled.
func classifyAcquireError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return &Error{Code: CodeCanceled, Message: "request canceled while awaiting an upstream slot"}
	}
	return &Error{Code: CodeOverloaded, Message: "upstream concurrency limit saturated: deadline elapsed before a slot was free"}
}

// notProcessed 报告 HTTP/2 上游是否保证没有处理请求：流被拒绝（REFUSED_STREAM），或上游关闭连接时
// 声明没有收到它（GOAWAY），依据是 RFC 9113 第 8.7 节。标准库没有导出这两种错误的类型，只能核对
// 错误文字；文字变化时请求按已经发出处理，结果是不重发。
func notProcessed(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "REFUSED_STREAM") || strings.Contains(msg, "graceful shutdown GOAWAY")
}

// classifyTransportError 归类没有得到完整响应的失败。只有请求确定没有写出（域名解析失败、
// 连接被拒、TLS 握手失败）或上游保证没有处理（见 notProcessed）时才可以重发；其余已经写出的
// 请求可能正在生成并计费，重发会重复付费。
func classifyTransportError(ctx context.Context, err error, sent bool) error {
	retryable, note := !sent && ctx.Err() == nil, ""
	if sent {
		note = " (the request had already been sent, so it was not repeated)"
	}
	switch {
	case ctx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded):
		return &Error{Code: CodeTimeout, Message: "request timed out: " + err.Error() + note, Retryable: retryable}
	case ctx.Err() == context.Canceled || errors.Is(err, context.Canceled):
		return &Error{Code: CodeCanceled, Message: "request canceled: " + err.Error()}
	default:
		return &Error{Code: CodeConnect, Message: "connection error: " + err.Error() + note, Retryable: retryable}
	}
}

// classifyStatusError 归类非 2xx 响应。429 和 503 带 Retry-After 时，上游明确表示没有处理本次
// 请求并给出了重试时间，等待后可以重发；其余失败（包括不带该头的 429 和 5xx）不重发，因为
// 5xx 可能发生在生成之后，而没有等待时间的 429 立即重发只会继续加重限流。
func classifyStatusError(status int, body, retryAfter string) error {
	snippet := errorSnippet(body)
	ra := parseRetryAfter(retryAfter)
	switch {
	case status == http.StatusTooManyRequests:
		return &Error{Code: CodeRateLimit, Status: status, Message: "rate limited: " + snippet, Retryable: ra > 0, RetryAfter: ra}
	case status == http.StatusNotFound:
		return &Error{Code: CodeModelUnavailable, Status: status, Message: "model or request rejected: " + snippet}
	case status == http.StatusBadRequest:
		// 400 里只有 model_not_found 一类属于"模型不可用"，其余（invalid_tools、参数错误）
		// 归为 invalid_request，避免把请求形态问题误报成模型问题。
		if code := upstreamErrorCode(snippet); code == "" || strings.Contains(code, "model") {
			return &Error{Code: CodeModelUnavailable, Status: status, Message: "model or request rejected: " + snippet}
		}
		return &Error{Code: CodeInvalidRequest, Status: status, Message: "request rejected by upstream: " + snippet}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return &Error{Code: CodeUpstreamStatus, Status: status, Message: "auth error: " + snippet}
	case status >= 500:
		return &Error{Code: CodeUpstreamStatus, Status: status, Message: "upstream server error: " + snippet, Retryable: ra > 0 && status == http.StatusServiceUnavailable, RetryAfter: ra}
	default:
		return &Error{Code: CodeUpstreamStatus, Status: status, Message: "unexpected status: " + snippet}
	}
}

// errorSnippet 从上游错误响应体中截取可读片段：grok2api 在流式请求出错时会在 JSON
// 错误对象后继续追加 SSE 帧（"data: {...}" / "data: [DONE]"），这些帧对调用方没有
// 信息量，只保留第一个 JSON 对象；非 JSON 响应体保留前 500 字节。
func errorSnippet(body string) string {
	snippet := strings.TrimSpace(body)
	if strings.HasPrefix(snippet, "{") {
		var first json.RawMessage
		dec := json.NewDecoder(strings.NewReader(snippet))
		if dec.Decode(&first) == nil {
			snippet = strings.TrimSpace(string(first))
		}
	}
	if idx := strings.Index(snippet, "\ndata:"); idx > 0 {
		snippet = strings.TrimSpace(snippet[:idx])
	}
	if len(snippet) > 500 {
		snippet = snippet[:500]
	}
	return snippet
}

// upstreamErrorCode 提取 OpenAI 风格错误体 {"error":{"code":...}} 中的 code，失败返回空串。
func upstreamErrorCode(snippet string) string {
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(snippet), &payload) != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(payload.Error.Code))
}

// newRequestID 生成随请求发出的编号。它只用于排查，取不到随机数时返回空串，请求照常发出。
func newRequestID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return "req_" + hex.EncodeToString(b[:])
}

// parseRetryAfter parses an HTTP Retry-After header value, which may be either
// a non-negative integer number of seconds or an HTTP-date. It returns 0 when
// the header is absent or unparsable (the resilience layer then falls back to
// its normal exponential backoff).
func parseRetryAfter(value string) time.Duration {
	v := strings.TrimSpace(value)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
