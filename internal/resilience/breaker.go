package resilience

import (
	"errors"
	"sync"
	"time"
)

// ErrCircuitOpen is returned by Breaker.Guard when the breaker is open and
// fast-failing instead of forwarding the call upstream.
var ErrCircuitOpen = errors.New("resilience: circuit breaker open")

// BreakerState is the circuit breaker's current state.
type BreakerState int

const (
	// StateClosed forwards all calls; failures are counted.
	StateClosed BreakerState = iota
	// StateOpen fast-fails all calls until the cooldown elapses.
	StateOpen
	// StateHalfOpen admits a limited number of probe calls to test
	// whether the upstream has recovered.
	StateHalfOpen
)

func (s BreakerState) String() string {
	switch s {
	case StateClosed:
		return "closed"
	case StateOpen:
		return "open"
	case StateHalfOpen:
		return "half-open"
	default:
		return "unknown"
	}
}

// BreakerConfig tunes a Breaker. Zero values fall back to sensible defaults.
type BreakerConfig struct {
	// FailureThreshold is the number of consecutive transport-class
	// failures that trips the breaker from closed to open. Default 5.
	FailureThreshold int
	// OpenDuration is the cooldown before an open breaker admits a
	// half-open probe. Default 30s.
	OpenDuration time.Duration
	// HalfOpenMaxProbes caps concurrent probe calls in half-open. Default 1.
	HalfOpenMaxProbes int
	// SuccessesToClose is the number of half-open successes required to
	// fully close the breaker. Default 1.
	SuccessesToClose int
}

func (c BreakerConfig) normalized() BreakerConfig {
	if c.FailureThreshold < 1 {
		c.FailureThreshold = 5
	}
	if c.OpenDuration <= 0 {
		c.OpenDuration = 30 * time.Second
	}
	if c.HalfOpenMaxProbes < 1 {
		c.HalfOpenMaxProbes = 1
	}
	if c.SuccessesToClose < 1 {
		c.SuccessesToClose = 1
	}
	return c
}

// Breaker is a circuit breaker that fast-fails when an upstream is
// unhealthy, giving it room to recover and shedding load instead of piling
// on doomed requests.
//
// Crucially, only transport-class failures (timeout, connect, 5xx, rate
// limit, a broken stream) should be classified as Failure. Client/model
// errors such as model_unavailable indicate a bad request, not an unhealthy
// upstream, and MUST NOT trip the breaker — otherwise one malformed model
// name could blackhole all traffic.
//
// A Breaker is safe for concurrent use.
type Breaker struct {
	cfg BreakerConfig
	now func() time.Time // injectable for tests

	mu                  sync.Mutex
	state               BreakerState
	consecutiveFailures int
	openedAt            time.Time
	halfOpenProbes      int
	halfOpenSuccesses   int
	// epoch 在每次状态切换时递增。放行时记下它，结果返回时若已改变，说明这次调用属于
	// 切换之前，不能用来判断当前状态。
	epoch uint64
}

// NewBreaker constructs a closed breaker.
func NewBreaker(cfg BreakerConfig) *Breaker {
	return &Breaker{
		cfg:   cfg.normalized(),
		now:   time.Now,
		state: StateClosed,
	}
}

// State returns the current state after applying any pending
// open -> half-open time transition.
func (b *Breaker) State() BreakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.maybeHalfOpen()
	return b.state
}

// Outcome is what one guarded call says about the upstream's health.
type Outcome int

const (
	// Neutral 表示这次调用说明不了上游是否健康，例如调用方取消、本地排队超时或模型名错误。
	// 它既不累计失败，也不清零失败计数，更不能让半开的熔断器恢复放行。
	Neutral Outcome = iota
	// Success 表示上游正常完成了一次调用。
	Success
	// Failure 表示传输或服务端故障。
	Failure
)

// Guard runs fn if the breaker admits it and records the outcome. A nil error
// is a Success; any other error is rated by classify and returned to the
// caller unchanged. Returns ErrCircuitOpen when the breaker rejects the call.
func (b *Breaker) Guard(fn func() error, classify func(error) Outcome) error {
	epoch, ok := b.admit()
	if !ok {
		return ErrCircuitOpen
	}
	// 用 defer 记录结果：fn 发生 panic 时按失败处理，半开状态的探测名额不会泄漏。
	outcome := Failure
	defer func() { b.record(epoch, outcome) }()
	err := fn()
	if err == nil {
		outcome = Success
	} else {
		outcome = classify(err)
	}
	return err
}

// admit reports whether a call may proceed and under which epoch. In half-open
// it admits up to HalfOpenMaxProbes concurrent probes.
func (b *Breaker) admit() (uint64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.maybeHalfOpen()
	switch b.state {
	case StateClosed:
		return b.epoch, true
	case StateHalfOpen:
		if b.halfOpenProbes < b.cfg.HalfOpenMaxProbes {
			b.halfOpenProbes++
			return b.epoch, true
		}
	}
	return 0, false
}

// record applies the outcome of an admitted call.
func (b *Breaker) record(epoch uint64, outcome Outcome) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if epoch != b.epoch {
		return
	}
	switch b.state {
	case StateClosed:
		switch outcome {
		case Failure:
			b.consecutiveFailures++
			if b.consecutiveFailures >= b.cfg.FailureThreshold {
				b.trip()
			}
		case Success:
			b.consecutiveFailures = 0
		}
	case StateHalfOpen:
		b.halfOpenProbes--
		switch outcome {
		case Failure:
			// Any probe failure immediately reopens the breaker.
			b.trip()
		case Success:
			b.halfOpenSuccesses++
			if b.halfOpenSuccesses >= b.cfg.SuccessesToClose {
				b.close()
			}
		}
	}
}

// maybeHalfOpen transitions open -> half-open once the cooldown elapses.
// The caller must hold b.mu.
func (b *Breaker) maybeHalfOpen() {
	if b.state == StateOpen && b.now().Sub(b.openedAt) >= b.cfg.OpenDuration {
		b.epoch++
		b.state = StateHalfOpen
		b.halfOpenProbes = 0
		b.halfOpenSuccesses = 0
	}
}

// trip moves the breaker to open. The caller must hold b.mu.
func (b *Breaker) trip() {
	b.epoch++
	b.state = StateOpen
	b.openedAt = b.now()
	b.consecutiveFailures = 0
	b.halfOpenProbes = 0
	b.halfOpenSuccesses = 0
}

// close moves the breaker to closed. The caller must hold b.mu.
func (b *Breaker) close() {
	b.epoch++
	b.state = StateClosed
	b.consecutiveFailures = 0
	b.halfOpenProbes = 0
	b.halfOpenSuccesses = 0
}
