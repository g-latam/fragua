package model

import (
	"fmt"
	"math"
	"sync"
	"time"
)

// Fragua Phase 0 authorized external budget thresholds (SMA-158).
const (
	DefaultInitialHardCapUSD CostUSD = 100.0
	DefaultSoftWarningUSD    CostUSD = 250.0
	Phase0CeilingUSD         CostUSD = 350.0
)

// ModelPricing defines explicit per-million-token USD pricing for a single model.
type ModelPricing struct {
	InputPerMillionUSD  float64
	OutputPerMillionUSD float64
}

// PricingTable maps model identifiers to explicit token pricing.
type PricingTable map[string]ModelPricing

// Validate ensures the pricing table is non-empty and contains only valid non-negative rates.
func (pt PricingTable) Validate() error {
	if len(pt) == 0 {
		return fmt.Errorf("%w: pricing table must contain at least one model", ErrInvalidRequest)
	}
	for modelName, rate := range pt {
		if modelName == "" {
			return fmt.Errorf("%w: pricing table contains empty model name", ErrInvalidRequest)
		}
		if math.IsNaN(rate.InputPerMillionUSD) || math.IsInf(rate.InputPerMillionUSD, 0) || rate.InputPerMillionUSD < 0 {
			return fmt.Errorf("%w: model %q has invalid input price", ErrInvalidRequest, modelName)
		}
		if math.IsNaN(rate.OutputPerMillionUSD) || math.IsInf(rate.OutputPerMillionUSD, 0) || rate.OutputPerMillionUSD < 0 {
			return fmt.Errorf("%w: model %q has invalid output price", ErrInvalidRequest, modelName)
		}
	}
	return nil
}

// Cost computes the USD cost for usage against the explicit rate for modelName.
func (pt PricingTable) Cost(modelName string, usage Usage) (CostUSD, error) {
	if usage.InputTokens < 0 || usage.OutputTokens < 0 {
		return 0, fmt.Errorf("%w: token counts must be >= 0", ErrInvalidRequest)
	}
	rate, ok := pt[modelName]
	if !ok {
		return 0, fmt.Errorf("%w: model %q not found in pricing table", ErrInvalidRequest, modelName)
	}
	usd := (float64(usage.InputTokens)*rate.InputPerMillionUSD + float64(usage.OutputTokens)*rate.OutputPerMillionUSD) / 1_000_000.0
	return CostUSD(usd), nil
}

// EstimateOutputCost computes the upper-bound output token cost for a prospective request.
func (pt PricingTable) EstimateOutputCost(modelName string, maxOutputTokens int) (CostUSD, bool) {
	if maxOutputTokens <= 0 {
		return 0, false
	}
	rate, ok := pt[modelName]
	if !ok {
		return 0, false
	}
	usd := (float64(maxOutputTokens) * rate.OutputPerMillionUSD) / 1_000_000.0
	return CostUSD(usd), true
}

// BudgetPolicy defines soft-warning and hard-stop limits for model API spending.
type BudgetPolicy struct {
	SoftWarningUSD CostUSD
	HardCapUSD     CostUSD
	CeilingUSD     CostUSD
}

// DefaultBudgetPolicy returns Fragua's Phase 0 Stage 1 policy:
// soft review warning at USD 250, hard stop at USD 100 initial stage, ceiling at USD 350.
func DefaultBudgetPolicy() BudgetPolicy {
	return BudgetPolicy{
		SoftWarningUSD: DefaultSoftWarningUSD,
		HardCapUSD:     DefaultInitialHardCapUSD,
		CeilingUSD:     Phase0CeilingUSD,
	}
}

// Phase0BenchmarkBudgetPolicy returns Fragua's Phase 0 benchmark policy:
// soft review warning at USD 250 and hard stop at the USD 350 Phase 0 ceiling.
func Phase0BenchmarkBudgetPolicy() BudgetPolicy {
	return BudgetPolicy{
		SoftWarningUSD: DefaultSoftWarningUSD,
		HardCapUSD:     Phase0CeilingUSD,
		CeilingUSD:     Phase0CeilingUSD,
	}
}

// Validate enforces positive finite limits and prevents exceeding CeilingUSD.
func (p BudgetPolicy) Validate() error {
	ceiling := p.CeilingUSD
	if ceiling == 0 {
		ceiling = Phase0CeilingUSD
	}
	if !isFinitePositive(float64(ceiling)) {
		return fmt.Errorf("%w: budget ceiling must be > 0", ErrInvalidRequest)
	}
	if !isFinitePositive(float64(p.HardCapUSD)) {
		return fmt.Errorf("%w: hard cap must be > 0", ErrInvalidRequest)
	}
	if p.HardCapUSD > ceiling {
		return fmt.Errorf("%w: hard cap %s exceeds authorized ceiling %s", ErrInvalidRequest, p.HardCapUSD, ceiling)
	}
	if math.IsNaN(float64(p.SoftWarningUSD)) || math.IsInf(float64(p.SoftWarningUSD), 0) || p.SoftWarningUSD < 0 {
		return fmt.Errorf("%w: soft warning must be >= 0", ErrInvalidRequest)
	}
	return nil
}

func isFinitePositive(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

// LedgerEntry records a single model invocation attempt (successful or failed).
type LedgerEntry struct {
	Timestamp    time.Time `json:"timestamp"`
	Provider     string    `json:"provider"`
	Model        string    `json:"model"`
	InputTokens  int       `json:"input_tokens"`
	OutputTokens int       `json:"output_tokens"`
	CostUSD      CostUSD   `json:"cost_usd"`
	Success      bool      `json:"success"`
	Error        string    `json:"error,omitempty"`
}

// LedgerSnapshot is an immutable point-in-time view of recorded usage and budget state.
type LedgerSnapshot struct {
	TotalCalls         int           `json:"total_calls"`
	SuccessfulCalls    int           `json:"successful_calls"`
	FailedCalls        int           `json:"failed_calls"`
	TotalInputTokens   int           `json:"total_input_tokens"`
	TotalOutputTokens  int           `json:"total_output_tokens"`
	TotalCostUSD       CostUSD       `json:"total_cost_usd"`
	RemainingUSD       CostUSD       `json:"remaining_usd"`
	HardCapUSD         CostUSD       `json:"hard_cap_usd"`
	SoftWarningUSD     CostUSD       `json:"soft_warning_usd"`
	SoftWarningReached bool          `json:"soft_warning_reached"`
	HardCapReached     bool          `json:"hard_cap_reached"`
	Entries            []LedgerEntry `json:"entries"`
}

// Ledger is a thread-safe accounting ledger enforcing Fragua's Phase 0 budget caps.
type Ledger struct {
	mu                sync.RWMutex
	policy            BudgetPolicy
	pricing           PricingTable
	totalCalls        int
	successfulCalls   int
	failedCalls       int
	totalInputTokens  int
	totalOutputTokens int
	totalCost         CostUSD
	entries           []LedgerEntry
	now               func() time.Time
}

// NewLedger constructs a validated, thread-safe accounting Ledger.
func NewLedger(policy BudgetPolicy, pricing PricingTable) (*Ledger, error) {
	if policy.CeilingUSD == 0 {
		policy.CeilingUSD = Phase0CeilingUSD
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	if err := pricing.Validate(); err != nil {
		return nil, err
	}

	pricingCopy := make(PricingTable, len(pricing))
	for k, v := range pricing {
		pricingCopy[k] = v
	}

	return &Ledger{
		policy:  policy,
		pricing: pricingCopy,
		now:     time.Now,
	}, nil
}

// CheckBudget verifies whether a new request with estimatedCost can proceed
// without exceeding HardCapUSD.
func (l *Ledger) CheckBudget(estimatedCost CostUSD) error {
	if math.IsNaN(float64(estimatedCost)) || math.IsInf(float64(estimatedCost), 0) || estimatedCost < 0 {
		return fmt.Errorf("%w: estimated cost must be >= 0", ErrInvalidRequest)
	}

	l.mu.RLock()
	defer l.mu.RUnlock()

	if l.totalCost >= l.policy.HardCapUSD {
		return fmt.Errorf("%w: spent %s reached hard cap %s", ErrBudgetExceeded, l.totalCost, l.policy.HardCapUSD)
	}
	if l.totalCost+estimatedCost > l.policy.HardCapUSD {
		return fmt.Errorf("%w: spent %s + estimated %s exceeds hard cap %s",
			ErrBudgetExceeded, l.totalCost, estimatedCost, l.policy.HardCapUSD)
	}
	return nil
}

// EstimateOutputCost estimates upper-bound output token cost for modelName using the ledger's pricing table.
func (l *Ledger) EstimateOutputCost(modelName string, maxOutputTokens int) (CostUSD, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.pricing.EstimateOutputCost(modelName, maxOutputTokens)
}

// Record logs every invocation attempt (including failed attempts) and computes USD cost
// from the ledger's explicit PricingTable.
func (l *Ledger) Record(provider, modelName string, usage Usage, callErr error) (LedgerEntry, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	var (
		cost       CostUSD
		pricingErr error
	)

	if usage.TotalTokens() > 0 || callErr == nil {
		cost, pricingErr = l.pricing.Cost(modelName, usage)
	}

	effectiveErr := callErr
	if effectiveErr == nil && pricingErr != nil {
		effectiveErr = pricingErr
	}

	entry := LedgerEntry{
		Timestamp:    l.now().UTC(),
		Provider:     provider,
		Model:        modelName,
		InputTokens:  usage.InputTokens,
		OutputTokens: usage.OutputTokens,
		CostUSD:      cost,
		Success:      effectiveErr == nil,
	}
	if effectiveErr != nil {
		entry.Error = effectiveErr.Error()
	}

	l.entries = append(l.entries, entry)
	l.totalCalls++
	if entry.Success {
		l.successfulCalls++
	} else {
		l.failedCalls++
	}
	l.totalInputTokens += usage.InputTokens
	l.totalOutputTokens += usage.OutputTokens
	l.totalCost += cost

	return entry, pricingErr
}

// SoftWarningReached reports whether cumulative spending reached SoftWarningUSD.
func (l *Ledger) SoftWarningReached() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.policy.SoftWarningUSD > 0 && l.totalCost >= l.policy.SoftWarningUSD
}

// TotalCostUSD returns cumulative recorded USD spending.
func (l *Ledger) TotalCostUSD() CostUSD {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.totalCost
}

// RemainingBudgetUSD returns remaining USD before HardCapUSD (clamped at 0).
func (l *Ledger) RemainingBudgetUSD() CostUSD {
	l.mu.RLock()
	defer l.mu.RUnlock()
	rem := l.policy.HardCapUSD - l.totalCost
	if rem < 0 {
		return 0
	}
	return rem
}

// Snapshot returns a thread-safe defensive copy of all ledger totals and entries.
func (l *Ledger) Snapshot() LedgerSnapshot {
	l.mu.RLock()
	defer l.mu.RUnlock()

	entriesCopy := make([]LedgerEntry, len(l.entries))
	copy(entriesCopy, l.entries)

	rem := l.policy.HardCapUSD - l.totalCost
	if rem < 0 {
		rem = 0
	}

	return LedgerSnapshot{
		TotalCalls:         l.totalCalls,
		SuccessfulCalls:    l.successfulCalls,
		FailedCalls:        l.failedCalls,
		TotalInputTokens:   l.totalInputTokens,
		TotalOutputTokens:  l.totalOutputTokens,
		TotalCostUSD:       l.totalCost,
		RemainingUSD:       rem,
		HardCapUSD:         l.policy.HardCapUSD,
		SoftWarningUSD:     l.policy.SoftWarningUSD,
		SoftWarningReached: l.policy.SoftWarningUSD > 0 && l.totalCost >= l.policy.SoftWarningUSD,
		HardCapReached:     l.totalCost >= l.policy.HardCapUSD,
		Entries:            entriesCopy,
	}
}
