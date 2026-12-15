package worker

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDefaultRunBudgetIsValidAndSafe(t *testing.T) {
	b := DefaultRunBudget()

	if err := b.Validate(); err != nil {
		t.Fatalf("DefaultRunBudget().Validate() unexpected error: %v", err)
	}
	if b.MaxSteps <= 0 || b.MaxSteps > 100 {
		t.Errorf("MaxSteps = %d, want bounded positive default", b.MaxSteps)
	}
	if b.MaxWallTime <= 0 || b.MaxWallTime > time.Hour {
		t.Errorf("MaxWallTime = %s, want bounded positive default", b.MaxWallTime)
	}
	if b.MaxTotalTokens <= 0 {
		t.Errorf("MaxTotalTokens = %d, want > 0", b.MaxTotalTokens)
	}
	if b.MaxToolOutputBytes <= 0 || b.MaxToolOutputBytes > 1<<20 {
		t.Errorf("MaxToolOutputBytes = %d, want bounded positive default", b.MaxToolOutputBytes)
	}
	if b.LeaseTTL <= 0 || b.LeaseTTL > 15*time.Minute {
		t.Errorf("LeaseTTL = %s, want bounded positive default", b.LeaseTTL)
	}
}

func TestRunBudgetWithDefaultsFillsZeroFields(t *testing.T) {
	def := DefaultRunBudget()

	partial := RunBudget{
		MaxSteps:       5,
		MaxTotalTokens: 1000,
	}
	resolved := partial.WithDefaults()

	if resolved.MaxSteps != 5 {
		t.Errorf("MaxSteps = %d, want 5", resolved.MaxSteps)
	}
	if resolved.MaxTotalTokens != 1000 {
		t.Errorf("MaxTotalTokens = %d, want 1000", resolved.MaxTotalTokens)
	}
	if resolved.MaxWallTime != def.MaxWallTime {
		t.Errorf("MaxWallTime = %s, want %s", resolved.MaxWallTime, def.MaxWallTime)
	}
	if resolved.MaxToolOutputBytes != def.MaxToolOutputBytes {
		t.Errorf("MaxToolOutputBytes = %d, want %d", resolved.MaxToolOutputBytes, def.MaxToolOutputBytes)
	}
	if resolved.LeaseTTL != def.LeaseTTL {
		t.Errorf("LeaseTTL = %s, want %s", resolved.LeaseTTL, def.LeaseTTL)
	}
}

func TestRunBudgetValidateRejectsInvalidLimits(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*RunBudget)
	}{
		{
			name:   "zero max steps",
			mutate: func(b *RunBudget) { b.MaxSteps = 0 },
		},
		{
			name:   "negative max steps",
			mutate: func(b *RunBudget) { b.MaxSteps = -1 },
		},
		{
			name:   "zero max wall time",
			mutate: func(b *RunBudget) { b.MaxWallTime = 0 },
		},
		{
			name:   "negative max wall time",
			mutate: func(b *RunBudget) { b.MaxWallTime = -time.Second },
		},
		{
			name:   "zero max total tokens",
			mutate: func(b *RunBudget) { b.MaxTotalTokens = 0 },
		},
		{
			name:   "negative max total tokens",
			mutate: func(b *RunBudget) { b.MaxTotalTokens = -10 },
		},
		{
			name:   "zero max tool output bytes",
			mutate: func(b *RunBudget) { b.MaxToolOutputBytes = 0 },
		},
		{
			name:   "negative max tool output bytes",
			mutate: func(b *RunBudget) { b.MaxToolOutputBytes = -128 },
		},
		{
			name:   "zero lease ttl",
			mutate: func(b *RunBudget) { b.LeaseTTL = 0 },
		},
		{
			name:   "negative lease ttl",
			mutate: func(b *RunBudget) { b.LeaseTTL = -time.Second },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := DefaultRunBudget()
			tc.mutate(&b)
			err := b.Validate()
			if err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
			if !errors.Is(err, ErrInvalidBudget) {
				t.Errorf("expected ErrInvalidBudget, got %v", err)
			}
		})
	}
}

func TestRunBudgetChecksEnforceSentinels(t *testing.T) {
	b := RunBudget{
		MaxSteps:           3,
		MaxWallTime:        10 * time.Second,
		MaxTotalTokens:     500,
		MaxToolOutputBytes: 16,
		LeaseTTL:           5 * time.Second,
	}

	if err := b.CheckStep(3); err != nil {
		t.Fatalf("CheckStep(3) unexpected error: %v", err)
	}
	if err := b.CheckStep(4); !errors.Is(err, ErrBudgetStepsExceeded) {
		t.Errorf("CheckStep(4) = %v, want ErrBudgetStepsExceeded", err)
	}

	if err := b.CheckTokens(500); err != nil {
		t.Fatalf("CheckTokens(500) unexpected error: %v", err)
	}
	if err := b.CheckTokens(501); !errors.Is(err, ErrBudgetTokensExceeded) {
		t.Errorf("CheckTokens(501) = %v, want ErrBudgetTokensExceeded", err)
	}

	if err := b.CheckWallTime(9 * time.Second); err != nil {
		t.Fatalf("CheckWallTime(9s) unexpected error: %v", err)
	}
	if err := b.CheckWallTime(10 * time.Second); !errors.Is(err, ErrBudgetTimeExceeded) {
		t.Errorf("CheckWallTime(10s) = %v, want ErrBudgetTimeExceeded", err)
	}
}

func TestRunBudgetTruncateToolOutput(t *testing.T) {
	b := RunBudget{
		MaxSteps:           1,
		MaxWallTime:        time.Second,
		MaxTotalTokens:     100,
		MaxToolOutputBytes: 10,
		LeaseTTL:           time.Second,
	}

	got, truncated := b.TruncateToolOutput("hello")
	if truncated || got != "hello" {
		t.Fatalf("short string: got (%q, %v), want (%q, false)", got, truncated, "hello")
	}

	got, truncated = b.TruncateToolOutput("0123456789abcdef")
	if !truncated {
		t.Fatalf("expected truncation for oversized string")
	}
	if len(got) > 10 {
		t.Errorf("truncated length %d exceeds limit 10 (%q)", len(got), got)
	}
	if !strings.HasPrefix("0123456789abcdef", got) {
		t.Errorf("truncated output %q is not a prefix of original", got)
	}

	// Ensure multi-byte UTF-8 rune boundaries are not split mid-rune.
	gotUTF8, truncatedUTF8 := b.TruncateToolOutput("áéíóúáéí")
	if !truncatedUTF8 {
		t.Fatalf("expected UTF-8 truncation")
	}
	if len(gotUTF8) > 10 {
		t.Errorf("UTF-8 truncated len %d > 10", len(gotUTF8))
	}
	if strings.ContainsRune(gotUTF8, '\uFFFD') {
		t.Errorf("UTF-8 truncation produced replacement char: %q", gotUTF8)
	}
}

func TestSentinelErrorsAreDistinct(t *testing.T) {
	sentinels := []error{
		ErrPlanNotApproved,
		ErrBudgetStepsExceeded,
		ErrBudgetTokensExceeded,
		ErrBudgetTimeExceeded,
		ErrToolDisallowed,
		ErrWorkerBusy,
		ErrInvalidBudget,
	}
	for i := range sentinels {
		if sentinels[i] == nil {
			t.Fatalf("sentinel[%d] is nil", i)
		}
		for j := i + 1; j < len(sentinels); j++ {
			if errors.Is(sentinels[i], sentinels[j]) {
				t.Errorf("sentinels[%d] (%v) unexpectedly matches sentinels[%d] (%v)", i, sentinels[i], j, sentinels[j])
			}
		}
	}
}
