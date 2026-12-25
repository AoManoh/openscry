package grok

import (
	"errors"
	"fmt"
	"time"
)

// Code classifies an upstream failure so callers (and ultimately the AI
// client) can see exactly why a search did not succeed. Per the openscry
// design principle, failures are always surfaced explicitly and are never
// masked by silently switching to a different model.
type Code string

const (
	// CodeModelUnavailable indicates the requested model/request was
	// rejected (e.g. HTTP 400/404). It is NOT retryable and MUST NOT
	// trigger an automatic switch to another model.
	CodeModelUnavailable Code = "model_unavailable"
	// CodeInvalidRequest 表示上游以 HTTP 400 拒绝了请求本身（如不支持的 tools 类型、
	// 参数非法），与"模型不可用"是两类不同的问题，分开归类便于调用方判断该改什么。
	CodeInvalidRequest Code = "invalid_request"
	// CodeUpstreamStatus is a non-success HTTP status not otherwise
	// classified (auth, 5xx, unexpected).
	CodeUpstreamStatus Code = "upstream_status"
	// CodeTimeout indicates the request exceeded its deadline.
	CodeTimeout Code = "timeout"
	// CodeConnect indicates a connection-level failure.
	CodeConnect Code = "connect"
	// CodeCanceled indicates the caller/client cancelled the request.
	CodeCanceled Code = "canceled"
	// CodeRateLimit indicates upstream throttling (HTTP 429).
	CodeRateLimit Code = "rate_limit"
	// CodeEmpty indicates a successful transport but empty content — a
	// failure class that must remain visible, not silently treated as OK.
	CodeEmpty Code = "empty"
	// CodeIncomplete 表示流中断、内容截断或上游未确认正常结束。已生成的内容不再重试。
	CodeIncomplete Code = "incomplete_response"
	// CodeDecode indicates a request/response (de)serialization failure.
	CodeDecode Code = "decode"
	// CodeOverloaded indicates the local upstream-concurrency limiter could
	// not grant a slot before the deadline elapsed. It is a LOCAL condition,
	// not an upstream-health signal, so it deliberately maps to neither a
	// retry nor a breaker failure (it must not trip the circuit breaker the
	// way CodeTimeout/CodeConnect do). The request was bounded on purpose;
	// the caller should back off (HTTP transport surfaces it as 503).
	CodeOverloaded Code = "overloaded"
)

// Error is the structured error returned by the grok client.
type Error struct {
	Code      Code
	Message   string
	Status    int  // HTTP status when applicable; 0 otherwise
	Retryable bool // whether sending the same generation again is safe (see classifyTransportError / classifyStatusError)
	// Sent 表示请求可能已经到达上游。生成按次计费，调用方据此判断再问一次会不会重复付费。
	Sent bool
	// CostUSD 是上游报告的费用。空答案也是一次已经计费的生成。
	CostUSD float64
	// RequestID 是随请求发出的 X-Request-ID，用于在网关的请求记录里找到同一次调用。
	RequestID string
	// RetryAfter carries the upstream's Retry-After hint (parsed from the
	// response header) on a 429/503. Zero means "no hint"; the resilience
	// layer honors it as the backoff delay instead of blind exponential
	// backoff so we do not retry while still throttled.
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("grok[%s]: %s", e.Code, e.Message)
	if e.Status != 0 {
		msg = fmt.Sprintf("grok[%s] (HTTP %d): %s", e.Code, e.Status, e.Message)
	}
	if e.RetryAfter > 0 {
		msg += fmt.Sprintf(" (upstream asks to retry after %s)", max(e.RetryAfter.Round(time.Second), time.Second))
	}
	if e.RequestID != "" {
		msg += " [request_id=" + e.RequestID + "]"
	}
	return msg
}

// Structured 返回供程序判断的错误字段。没有取得的信息不输出，调用方不会把零值当成事实。
func (e *Error) Structured() map[string]any {
	m := map[string]any{"code": e.Code, "message": e.Message, "retryable": e.Retryable, "sent": e.Sent}
	if e.Status != 0 {
		m["status"] = e.Status
	}
	if e.RetryAfter > 0 {
		m["retry_after_ms"] = e.RetryAfter.Milliseconds()
	}
	if e.RequestID != "" {
		m["request_id"] = e.RequestID
	}
	return m
}

// AsError extracts a *Error from err, unwrapping wrapped errors (errors.As)
// so classification stays correct even if a caller wraps the error with %w.
func AsError(err error) (*Error, bool) {
	var ge *Error
	if errors.As(err, &ge) {
		return ge, true
	}
	return nil, false
}
