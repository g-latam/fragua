package worker

import (
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

// Safe default operational limits for a single bounded local worker run.
const (
	DefaultMaxSteps           = 20
	DefaultMaxWallTime        = 10 * time.Minute
	DefaultMaxTotalTokens     = 200_000
	DefaultMaxToolOutputBytes = 64 * 1024 // 64 KiB
	DefaultLeaseTTL           = 60 * time.Second
)

// Typed sentinel errors returned across worker lifecycle, budget enforcement,
// human approval gating, concurrency control, and tool dispatch.
var (
	ErrPlanNotApproved      = errors.New("worker: valid human plan approval required")
	ErrBudgetStepsExceeded  = errors.New("worker: step budget exceeded")
	ErrBudgetTokensExceeded = errors.New("worker: token budget exceeded")
	ErrBudgetTimeExceeded   = errors.New("worker: wall time budget exceeded")
	ErrToolDisallowed       = errors.New("worker: tool call disallowed")
	ErrWorkerBusy           = errors.New("worker: busy (concurrency limit 1)")
	ErrInvalidBudget        = errors.New("worker: invalid run budget")
)

// RunBudget bounds steps, wall-clock runtime, total tokens, per-tool output size,
// and durable lease TTL for a bounded local worker execution.
type RunBudget struct {
	MaxSteps           int
	MaxWallTime        time.Duration
	MaxTotalTokens     int
	MaxToolOutputBytes int
	LeaseTTL           time.Duration
}

// DefaultRunBudget returns Fragua's fail-closed default operational limits for a single run.
func DefaultRunBudget() RunBudget {
	return RunBudget{
		MaxSteps:           DefaultMaxSteps,
		MaxWallTime:        DefaultMaxWallTime,
		MaxTotalTokens:     DefaultMaxTotalTokens,
		MaxToolOutputBytes: DefaultMaxToolOutputBytes,
		LeaseTTL:           DefaultLeaseTTL,
	}
}

// WithDefaults replaces unset (zero) fields with safe defaults while preserving
// explicit positive or invalid negative values so Validate can still catch them.
func (b RunBudget) WithDefaults() RunBudget {
	def := DefaultRunBudget()
	if b.MaxSteps == 0 {
		b.MaxSteps = def.MaxSteps
	}
	if b.MaxWallTime == 0 {
		b.MaxWallTime = def.MaxWallTime
	}
	if b.MaxTotalTokens == 0 {
		b.MaxTotalTokens = def.MaxTotalTokens
	}
	if b.MaxToolOutputBytes == 0 {
		b.MaxToolOutputBytes = def.MaxToolOutputBytes
	}
	if b.LeaseTTL == 0 {
		b.LeaseTTL = def.LeaseTTL
	}
	return b
}

// Validate verifies that every RunBudget limit is strictly positive.
func (b RunBudget) Validate() error {
	if b.MaxSteps <= 0 {
		return fmt.Errorf("%w: max_steps must be > 0, got %d", ErrInvalidBudget, b.MaxSteps)
	}
	if b.MaxWallTime <= 0 {
		return fmt.Errorf("%w: max_wall_time must be > 0, got %s", ErrInvalidBudget, b.MaxWallTime)
	}
	if b.MaxTotalTokens <= 0 {
		return fmt.Errorf("%w: max_total_tokens must be > 0, got %d", ErrInvalidBudget, b.MaxTotalTokens)
	}
	if b.MaxToolOutputBytes <= 0 {
		return fmt.Errorf("%w: max_tool_output_bytes must be > 0, got %d", ErrInvalidBudget, b.MaxToolOutputBytes)
	}
	if b.LeaseTTL <= 0 {
		return fmt.Errorf("%w: lease_ttl must be > 0, got %s", ErrInvalidBudget, b.LeaseTTL)
	}
	return nil
}

// CheckStep returns ErrBudgetStepsExceeded when step exceeds MaxSteps.
func (b RunBudget) CheckStep(step int) error {
	if step > b.MaxSteps {
		return fmt.Errorf("%w: step %d exceeds max_steps %d", ErrBudgetStepsExceeded, step, b.MaxSteps)
	}
	return nil
}

// CheckTokens returns ErrBudgetTokensExceeded when totalTokens exceeds MaxTotalTokens.
func (b RunBudget) CheckTokens(totalTokens int) error {
	if totalTokens > b.MaxTotalTokens {
		return fmt.Errorf("%w: used %d tokens exceeds max_total_tokens %d", ErrBudgetTokensExceeded, totalTokens, b.MaxTotalTokens)
	}
	return nil
}

// CheckWallTime returns ErrBudgetTimeExceeded when elapsed meets or exceeds MaxWallTime.
func (b RunBudget) CheckWallTime(elapsed time.Duration) error {
	if elapsed >= b.MaxWallTime {
		return fmt.Errorf("%w: elapsed %s reached max_wall_time %s", ErrBudgetTimeExceeded, elapsed, b.MaxWallTime)
	}
	return nil
}

// TruncateToolOutput truncates s to at most MaxToolOutputBytes without splitting a UTF-8 rune.
func (b RunBudget) TruncateToolOutput(s string) (string, bool) {
	limit := b.MaxToolOutputBytes
	if limit <= 0 {
		limit = DefaultMaxToolOutputBytes
	}
	return truncateUTF8Bytes(s, limit)
}

func truncateUTF8Bytes(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(s) > 0
	}
	if len(s) <= maxBytes {
		return s, false
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end], true
}
