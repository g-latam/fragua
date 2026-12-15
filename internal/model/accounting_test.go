package model

import (
	"errors"
	"math"
	"sync"
	"testing"
)

func TestDefaultBudgetPolicy(t *testing.T) {
	p := DefaultBudgetPolicy()
	if p.SoftWarningUSD != 250 {
		t.Errorf("DefaultBudgetPolicy().SoftWarningUSD = %v, want 250", p.SoftWarningUSD)
	}
	if p.HardCapUSD != 100 {
		t.Errorf("DefaultBudgetPolicy().HardCapUSD = %v, want 100", p.HardCapUSD)
	}
	if p.CeilingUSD != 350 {
		t.Errorf("DefaultBudgetPolicy().CeilingUSD = %v, want 350", p.CeilingUSD)
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("DefaultBudgetPolicy().Validate() unexpected error: %v", err)
	}
}

func TestNewLedgerValidatesPolicyAndPricing(t *testing.T) {
	validPricing := PricingTable{
		"gpt-5-mini": {InputPerMillionUSD: 0.25, OutputPerMillionUSD: 2.00},
	}

	tests := []struct {
		name    string
		policy  BudgetPolicy
		pricing PricingTable
		wantErr bool
	}{
		{
			name:    "default initial stage policy succeeds",
			policy:  DefaultBudgetPolicy(),
			pricing: validPricing,
			wantErr: false,
		},
		{
			name:    "configurable up to 350 USD ceiling succeeds",
			policy:  BudgetPolicy{SoftWarningUSD: 250, HardCapUSD: 350},
			pricing: validPricing,
			wantErr: false,
		},
		{
			name:    "hard cap above Phase 0 350 USD ceiling rejected",
			policy:  BudgetPolicy{SoftWarningUSD: 250, HardCapUSD: 351},
			pricing: validPricing,
			wantErr: true,
		},
		{
			name:    "zero hard cap rejected",
			policy:  BudgetPolicy{SoftWarningUSD: 250, HardCapUSD: 0},
			pricing: validPricing,
			wantErr: true,
		},
		{
			name:    "negative soft warning rejected",
			policy:  BudgetPolicy{SoftWarningUSD: -1, HardCapUSD: 100},
			pricing: validPricing,
			wantErr: true,
		},
		{
			name:   "negative input price rejected",
			policy: DefaultBudgetPolicy(),
			pricing: PricingTable{
				"gpt-5-mini": {InputPerMillionUSD: -0.1, OutputPerMillionUSD: 2.0},
			},
			wantErr: true,
		},
		{
			name:    "empty pricing table rejected",
			policy:  DefaultBudgetPolicy(),
			pricing: PricingTable{},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewLedger(tc.policy, tc.pricing)
			if tc.wantErr && err == nil {
				t.Fatalf("NewLedger() succeeded, want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("NewLedger() unexpected error: %v", err)
			}
		})
	}
}

func TestLedgerTracksSuccessfulAndFailedCallsAndComputesCost(t *testing.T) {
	pricing := PricingTable{
		"gpt-5-mini": {InputPerMillionUSD: 1.00, OutputPerMillionUSD: 4.00},
	}
	ledger, err := NewLedger(DefaultBudgetPolicy(), pricing)
	if err != nil {
		t.Fatalf("NewLedger() error: %v", err)
	}

	// Successful call: 500k input ($0.50) + 250k output ($1.00) = $1.50
	entry1, err := ledger.Record("openai", "gpt-5-mini", Usage{
		InputTokens:  500_000,
		OutputTokens: 250_000,
	}, nil)
	if err != nil {
		t.Fatalf("Record(success) error: %v", err)
	}
	if math.Abs(float64(entry1.CostUSD)-1.50) > 1e-9 {
		t.Errorf("entry1.CostUSD = %v, want 1.50", entry1.CostUSD)
	}
	if !entry1.Success {
		t.Errorf("entry1.Success = false, want true")
	}

	// Failed call (e.g. rate limited, 0 tokens) must still be tracked.
	entry2, err := ledger.Record("openai", "gpt-5-mini", Usage{}, ErrRateLimited)
	if err != nil {
		t.Fatalf("Record(failed) error: %v", err)
	}
	if entry2.Success {
		t.Errorf("entry2.Success = true, want false")
	}
	if entry2.CostUSD != 0 {
		t.Errorf("entry2.CostUSD = %v, want 0", entry2.CostUSD)
	}
	if entry2.Error == "" {
		t.Errorf("entry2.Error must record failure reason")
	}

	// Failed call after partial provider usage (e.g. invalid tool call) still accounts tokens & cost.
	entry3, err := ledger.Record("openai", "gpt-5-mini", Usage{
		InputTokens:  100_000,
		OutputTokens: 50_000,
	}, ErrInvalidToolCall)
	if err != nil {
		t.Fatalf("Record(failed with usage) error: %v", err)
	}
	if entry3.Success {
		t.Errorf("entry3.Success = true, want false")
	}
	// 100k * 1/1M ($0.10) + 50k * 4/1M ($0.20) = $0.30
	if math.Abs(float64(entry3.CostUSD)-0.30) > 1e-9 {
		t.Errorf("entry3.CostUSD = %v, want 0.30", entry3.CostUSD)
	}

	snap := ledger.Snapshot()
	if snap.TotalCalls != 3 || snap.SuccessfulCalls != 1 || snap.FailedCalls != 2 {
		t.Errorf("call counts = (total=%d, ok=%d, fail=%d), want (3, 1, 2)",
			snap.TotalCalls, snap.SuccessfulCalls, snap.FailedCalls)
	}
	if snap.TotalInputTokens != 600_000 || snap.TotalOutputTokens != 300_000 {
		t.Errorf("tokens = (%d, %d), want (600000, 300000)", snap.TotalInputTokens, snap.TotalOutputTokens)
	}
	if math.Abs(float64(snap.TotalCostUSD)-1.80) > 1e-9 {
		t.Errorf("TotalCostUSD = %v, want 1.80", snap.TotalCostUSD)
	}
	if math.Abs(float64(snap.RemainingUSD)-98.20) > 1e-9 {
		t.Errorf("RemainingUSD = %v, want 98.20", snap.RemainingUSD)
	}
	if len(snap.Entries) != 3 {
		t.Fatalf("len(snap.Entries) = %d, want 3", len(snap.Entries))
	}
}

func TestLedgerSoftWarningAndHardCapEnforcement(t *testing.T) {
	pricing := PricingTable{
		"gpt-5": {InputPerMillionUSD: 100.0, OutputPerMillionUSD: 100.0},
	}
	// Configure Phase 0 full benchmark cap (350 USD) with soft warning at 250 USD.
	ledger, err := NewLedger(Phase0BenchmarkBudgetPolicy(), pricing)
	if err != nil {
		t.Fatalf("NewLedger() error: %v", err)
	}

	// Spend $240 -> below soft warning.
	if _, err := ledger.Record("openai", "gpt-5", Usage{InputTokens: 2_400_000}, nil); err != nil {
		t.Fatalf("Record($240) error: %v", err)
	}
	if ledger.SoftWarningReached() {
		t.Fatalf("SoftWarningReached() = true at $240, want false")
	}

	// Spend $15 -> total $255 -> crosses soft warning ($250) but below hard cap ($350).
	if _, err := ledger.Record("openai", "gpt-5", Usage{InputTokens: 150_000}, nil); err != nil {
		t.Fatalf("Record($15) error: %v", err)
	}
	if !ledger.SoftWarningReached() {
		t.Fatalf("SoftWarningReached() = false at $255, want true")
	}
	if err := ledger.CheckBudget(50); err != nil {
		t.Fatalf("CheckBudget($50) at $255/$350 unexpected error: %v", err)
	}

	// Prospective request estimated at $100 would exceed $350 cap ($255 + $100 = $355) -> refuse before sending.
	if err := ledger.CheckBudget(100); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("CheckBudget($100) at $255/$350 error = %v, want ErrBudgetExceeded", err)
	}

	// Reach hard cap ($350).
	if _, err := ledger.Record("openai", "gpt-5", Usage{InputTokens: 950_000}, nil); err != nil {
		t.Fatalf("Record($95) error: %v", err)
	}
	if err := ledger.CheckBudget(0); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("CheckBudget(0) at $350/$350 error = %v, want ErrBudgetExceeded", err)
	}
	if !ledger.Snapshot().HardCapReached {
		t.Errorf("Snapshot().HardCapReached = false at $350/$350, want true")
	}
}

func TestLedgerRejectsUnknownModelWithTokens(t *testing.T) {
	pricing := PricingTable{
		"gpt-5-mini": {InputPerMillionUSD: 0.25, OutputPerMillionUSD: 2.00},
	}
	ledger, err := NewLedger(DefaultBudgetPolicy(), pricing)
	if err != nil {
		t.Fatalf("NewLedger() error: %v", err)
	}

	_, err = ledger.Record("openai", "unknown-model", Usage{InputTokens: 100}, nil)
	if err == nil {
		t.Fatalf("Record(unknown-model) succeeded, want error")
	}
	// Even unpriced calls are still recorded in the ledger so attempts are never lost.
	if snap := ledger.Snapshot(); snap.TotalCalls != 1 {
		t.Errorf("TotalCalls = %d, want 1", snap.TotalCalls)
	}
}

func TestLedgerConcurrencySafety(t *testing.T) {
	pricing := PricingTable{
		"gpt-5-mini": {InputPerMillionUSD: 1.0, OutputPerMillionUSD: 1.0},
	}
	ledger, err := NewLedger(DefaultBudgetPolicy(), pricing)
	if err != nil {
		t.Fatalf("NewLedger() error: %v", err)
	}

	const workers = 16
	const perWorker = 25

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				_ = ledger.CheckBudget(0.01)
				if i%5 == 0 {
					_, _ = ledger.Record("mock", "gpt-5-mini", Usage{}, ErrTimeout)
				} else {
					_, _ = ledger.Record("mock", "gpt-5-mini", Usage{
						InputTokens:  1000,
						OutputTokens: 500,
					}, nil)
				}
				_ = ledger.Snapshot()
			}
		}(w)
	}
	wg.Wait()

	snap := ledger.Snapshot()
	wantCalls := workers * perWorker
	if snap.TotalCalls != wantCalls {
		t.Fatalf("TotalCalls = %d, want %d", snap.TotalCalls, wantCalls)
	}
	wantSuccess := workers * (perWorker - perWorker/5)
	if snap.SuccessfulCalls != wantSuccess {
		t.Errorf("SuccessfulCalls = %d, want %d", snap.SuccessfulCalls, wantSuccess)
	}
	wantFailed := workers * (perWorker / 5)
	if snap.FailedCalls != wantFailed {
		t.Errorf("FailedCalls = %d, want %d", snap.FailedCalls, wantFailed)
	}
}
