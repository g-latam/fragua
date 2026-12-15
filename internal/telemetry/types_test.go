package telemetry

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/model"
)

func TestCostBreakdownValidationAndTotals(t *testing.T) {
	t.Parallel()

	valid := CostBreakdown{
		SubscriptionUSD:    20.0,
		VariableModelUSD:   12.5,
		VariableCIInfraUSD: 3.25,
		HumanActiveMinutes: 45,
		HumanReviewMinutes: 15,
		HumanHourlyRateUSD: 0, // time-only comparison
		HardwareAssumed:    false,
	}

	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid CostBreakdown, got error: %v", err)
	}
	if got := valid.ExternalVariableUSD(); got != model.CostUSD(15.75) {
		t.Fatalf("ExternalVariableUSD() = %v, want 15.75", got)
	}
	if got := valid.DirectCostUSD(); got != model.CostUSD(35.75) {
		t.Fatalf("DirectCostUSD() = %v, want 35.75", got)
	}
	if got := valid.HumanLaborUSD(); got != 0 {
		t.Fatalf("HumanLaborUSD() with 0 rate = %v, want 0", got)
	}

	withRate := valid
	withRate.HumanHourlyRateUSD = 80.0
	if got := withRate.HumanLaborUSD(); got != model.CostUSD(60.0) {
		t.Fatalf("HumanLaborUSD() = %v, want 60.0", got)
	}

	invalidCases := []struct {
		name string
		cost CostBreakdown
	}{
		{"negative subscription", CostBreakdown{SubscriptionUSD: -0.01}},
		{"negative variable model", CostBreakdown{VariableModelUSD: -1}},
		{"negative variable ci", CostBreakdown{VariableCIInfraUSD: -0.5}},
		{"negative human active minutes", CostBreakdown{HumanActiveMinutes: -1}},
		{"negative human review minutes", CostBreakdown{HumanReviewMinutes: -0.1}},
		{"negative hourly rate", CostBreakdown{HumanHourlyRateUSD: -10}},
		{"NaN subscription", CostBreakdown{SubscriptionUSD: model.CostUSD(math.NaN())}},
		{"+Inf variable model", CostBreakdown{VariableModelUSD: model.CostUSD(math.Inf(1))}},
		{"-Inf variable ci", CostBreakdown{VariableCIInfraUSD: model.CostUSD(math.Inf(-1))}},
		{"NaN active minutes", CostBreakdown{HumanActiveMinutes: math.NaN()}},
		{"+Inf review minutes", CostBreakdown{HumanReviewMinutes: math.Inf(1)}},
		{"NaN hourly rate", CostBreakdown{HumanHourlyRateUSD: model.CostUSD(math.NaN())}},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cost.Validate()
			if err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
			if !errors.Is(err, ErrInvalidTelemetry) {
				t.Fatalf("expected ErrInvalidTelemetry, got %v", err)
			}
		})
	}
}

func TestResourceSampleValidation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)

	validNoEnergy := ResourceSample{
		Timestamp:   now,
		CPUPercent:  42.5,
		MemoryMiB:   1024,
		DiskMiB:     2048,
		DurationSec: 120,
	}
	if err := validNoEnergy.Validate(); err != nil {
		t.Fatalf("expected valid sample without energy estimate, got %v", err)
	}

	validWithEnergy := ResourceSample{
		Timestamp:      now,
		CPUPercent:     65.0,
		MemoryMiB:      2048,
		DiskMiB:        4096,
		DurationSec:    360,
		EstimatedWatts: 28.5,
		EnergyMethod:   "host-tdp-linear-estimate",
	}
	if err := validWithEnergy.Validate(); err != nil {
		t.Fatalf("expected valid sample with declared energy method, got %v", err)
	}

	invalidCases := []struct {
		name   string
		sample ResourceSample
	}{
		{"negative cpu", ResourceSample{CPUPercent: -1}},
		{"negative memory", ResourceSample{MemoryMiB: -1}},
		{"negative disk", ResourceSample{DiskMiB: -1}},
		{"negative duration", ResourceSample{DurationSec: -1}},
		{"negative watts", ResourceSample{EstimatedWatts: -5, EnergyMethod: "host-tdp-linear-estimate"}},
		{"NaN cpu", ResourceSample{CPUPercent: math.NaN()}},
		{"+Inf memory", ResourceSample{MemoryMiB: math.Inf(1)}},
		{"-Inf disk", ResourceSample{DiskMiB: math.Inf(-1)}},
		{"NaN duration", ResourceSample{DurationSec: math.NaN()}},
		{"+Inf watts", ResourceSample{EstimatedWatts: math.Inf(1), EnergyMethod: "host-tdp-linear-estimate"}},
		{"missing energy method when watts > 0", ResourceSample{DurationSec: 60, EstimatedWatts: 15.0}},
		{"whitespace energy method when watts > 0", ResourceSample{DurationSec: 60, EstimatedWatts: 15.0, EnergyMethod: "   "}},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.sample.Validate()
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !errors.Is(err, ErrInvalidTelemetry) {
				t.Fatalf("expected ErrInvalidTelemetry, got %v", err)
			}
		})
	}
}

func TestTaskRecordValidation(t *testing.T) {
	t.Parallel()

	base := func() TaskRecord {
		return TaskRecord{
			TaskID:               "task-01",
			Category:             CategoryBug,
			Attempts:             2,
			FailedAttempts:       1,
			Accepted:             true,
			CorrectionRounds:     1,
			InputTokens:          4000,
			OutputTokens:         1200,
			ModelCalls:           3,
			FailedModelCalls:     1,
			Costs:                CostBreakdown{VariableModelUSD: 0.42, VariableCIInfraUSD: 0.05, HumanActiveMinutes: 20, HumanReviewMinutes: 12},
			BaselineHumanMinutes: 60,
			BaselineSource:       BaselineMeasured,
		}
	}

	if err := base().Validate(); err != nil {
		t.Fatalf("expected valid TaskRecord, got %v", err)
	}

	categories := []TaskCategory{CategoryBug, CategoryFeature, CategoryRefactor, CategoryAmbiguous, CategoryBlocked}
	for _, cat := range categories {
		r := base()
		r.Category = cat
		if err := r.Validate(); err != nil {
			t.Fatalf("expected category %q to be valid, got %v", cat, err)
		}
	}

	if !CategoryBug.IsImplementable() || !CategoryFeature.IsImplementable() || !CategoryRefactor.IsImplementable() {
		t.Fatalf("bug, feature, refactor must be implementable")
	}
	if CategoryAmbiguous.IsImplementable() || CategoryBlocked.IsImplementable() {
		t.Fatalf("ambiguous and blocked must not be implementable")
	}
	if !CategoryAmbiguous.IsSpecialCase() || !CategoryBlocked.IsSpecialCase() {
		t.Fatalf("ambiguous and blocked must be special cases")
	}

	rEst := base()
	rEst.BaselineSource = BaselineEstimated
	if err := rEst.Validate(); err != nil {
		t.Fatalf("expected estimated baseline source to be valid, got %v", err)
	}

	invalidCases := []struct {
		name   string
		mutate func(*TaskRecord)
	}{
		{"empty task id", func(r *TaskRecord) { r.TaskID = "   " }},
		{"invalid category", func(r *TaskRecord) { r.Category = "chore" }},
		{"missing baseline source", func(r *TaskRecord) { r.BaselineSource = "" }},
		{"invalid baseline source", func(r *TaskRecord) { r.BaselineSource = "guessed" }},
		{"negative baseline minutes", func(r *TaskRecord) { r.BaselineHumanMinutes = -5 }},
		{"NaN baseline minutes", func(r *TaskRecord) { r.BaselineHumanMinutes = math.NaN() }},
		{"+Inf baseline minutes", func(r *TaskRecord) { r.BaselineHumanMinutes = math.Inf(1) }},
		{"negative attempts", func(r *TaskRecord) { r.Attempts = -1 }},
		{"negative failed attempts", func(r *TaskRecord) { r.FailedAttempts = -1 }},
		{"failed attempts exceed attempts", func(r *TaskRecord) { r.Attempts = 1; r.FailedAttempts = 2 }},
		{"negative correction rounds", func(r *TaskRecord) { r.CorrectionRounds = -1 }},
		{"negative input tokens", func(r *TaskRecord) { r.InputTokens = -10 }},
		{"negative output tokens", func(r *TaskRecord) { r.OutputTokens = -10 }},
		{"negative model calls", func(r *TaskRecord) { r.ModelCalls = -1 }},
		{"negative failed model calls", func(r *TaskRecord) { r.FailedModelCalls = -1 }},
		{"failed model calls exceed model calls", func(r *TaskRecord) { r.ModelCalls = 1; r.FailedModelCalls = 2 }},
		{"invalid costs", func(r *TaskRecord) { r.Costs.VariableModelUSD = -0.1 }},
		{"invalid resource sample", func(r *TaskRecord) {
			r.Resources = []ResourceSample{{DurationSec: 10, EstimatedWatts: 20}}
		}},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			r := base()
			tc.mutate(&r)
			err := r.Validate()
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !errors.Is(err, ErrInvalidTelemetry) {
				t.Fatalf("expected ErrInvalidTelemetry, got %v", err)
			}
		})
	}
}

func TestBudgetAlertLevelValidity(t *testing.T) {
	t.Parallel()

	validLevels := []BudgetAlertLevel{
		BudgetAlertOK,
		BudgetAlertStage1CapReached,
		BudgetAlertReviewThreshold,
		BudgetAlertCeilingReached,
		BudgetAlertOverAuthorizedLimit,
	}
	for _, level := range validLevels {
		if !level.Valid() {
			t.Fatalf("expected alert level %q to be valid", level)
		}
	}
	if BudgetAlertLevel("unknown").Valid() {
		t.Fatalf("expected unknown alert level to be invalid")
	}
}
