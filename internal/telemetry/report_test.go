package telemetry

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/model"
)

func TestBuildReportZeroAcceptedTasksNoNaN(t *testing.T) {
	t.Parallel()

	c := NewCollector()
	_ = c.UpsertTask(TaskRecord{
		TaskID:               "task-fail-1",
		Category:             CategoryBug,
		Attempts:             2,
		FailedAttempts:       2,
		Accepted:             false,
		ModelCalls:           4,
		FailedModelCalls:     2,
		InputTokens:          10000,
		OutputTokens:         2000,
		BaselineHumanMinutes: 40,
		BaselineSource:       BaselineMeasured,
		Costs: CostBreakdown{
			SubscriptionUSD:    10.0,
			VariableModelUSD:   4.50,
			VariableCIInfraUSD: 1.50,
			HumanActiveMinutes: 30,
			HumanReviewMinutes: 15,
			HardwareAssumed:    false,
		},
	})

	report, err := BuildReport(c, ReportOptions{
		BenchmarkComplete: false,
		GeneratedAt:       time.Date(2026, 12, 15, 4, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("BuildReport failed: %v", err)
	}

	if !report.PartialData {
		t.Fatalf("expected PartialData=true when 0 tasks accepted and benchmark incomplete")
	}
	if report.CostPerAcceptedTaskAvailable {
		t.Fatalf("expected CostPerAcceptedTaskAvailable=false when AcceptedTasks=0")
	}
	if math.IsNaN(float64(report.CostPerAcceptedTaskUSD)) || math.IsInf(float64(report.CostPerAcceptedTaskUSD), 0) {
		t.Fatalf("CostPerAcceptedTaskUSD must never be NaN/Inf, got %v", report.CostPerAcceptedTaskUSD)
	}
	if report.CostPerAcceptedTaskUSD != 0 {
		t.Fatalf("CostPerAcceptedTaskUSD = %v, want 0 when unavailable", report.CostPerAcceptedTaskUSD)
	}
	if report.TotalExternalVariableUSD != 6.00 || report.SubscriptionUSD != 10.00 || report.TotalDirectCostUSD != 16.00 {
		t.Fatalf("unexpected totals: external=%v sub=%v direct=%v",
			report.TotalExternalVariableUSD, report.SubscriptionUSD, report.TotalDirectCostUSD)
	}
	if report.FailedAttempts != 2 {
		t.Fatalf("FailedAttempts = %d, want 2", report.FailedAttempts)
	}

	joined := strings.ToLower(strings.Join(report.Disclosures, "\n"))
	for _, want := range []string{"0 accepted", "pre-benchmark", "hardware", "invoice"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected disclosures to mention %q, got:\n%s", want, joined)
		}
	}

	raw, err := MarshalJSON(report)
	if err != nil {
		t.Fatalf("MarshalJSON failed: %v", err)
	}
	if strings.Contains(string(raw), "NaN") || strings.Contains(string(raw), "Inf") {
		t.Fatalf("JSON output must not contain NaN/Inf: %s", raw)
	}

	md := RenderMarkdown(report)
	if !strings.Contains(md, "N/A (0 accepted tasks)") {
		t.Fatalf("Markdown must explicitly render N/A when 0 tasks accepted, got:\n%s", md)
	}
}

func TestBuildReportAmortizesFailedAttemptsMediansAndEstimatedBaselines(t *testing.T) {
	t.Parallel()

	c := NewCollector()
	// 4 tasks (even count for median):
	// Review minutes: [10, 20, 30, 50] -> exact median = 25.0 (<= 30 threshold met)
	// Accepted tasks: 2 (task-1, task-2)
	// Costs across ALL tasks (including failed task-3 and special-case task-4):
	//   Subscription: 20
	//   VariableModel: 5 + 7 + 8 + 2 = 22
	//   VariableCIInfra: 1 + 2 + 4 + 1 = 8
	//   TotalExternalVariable = 30
	//   TotalDirect = 50
	//   CostPerAcceptedTaskUSD = 50 / 2 = 25.00
	// Baseline minutes: 100 + 80 + 60 + 40 = 280
	// HumanActiveMinutes: 40 + 40 + 50 + 10 = 140
	// ActiveHumanTimeReductionPct = ((280 - 140) / 280) * 100 = 50.0% (>= 25% met)
	records := []TaskRecord{
		{
			TaskID:               "task-1",
			Category:             CategoryBug,
			Attempts:             1,
			FailedAttempts:       0,
			Accepted:             true,
			CorrectionRounds:     0,
			ModelCalls:           2,
			InputTokens:          2000,
			OutputTokens:         800,
			BaselineHumanMinutes: 100,
			BaselineSource:       BaselineMeasured,
			Costs: CostBreakdown{
				SubscriptionUSD:    20,
				VariableModelUSD:   5,
				VariableCIInfraUSD: 1,
				HumanActiveMinutes: 40,
				HumanReviewMinutes: 10,
			},
			Resources: []ResourceSample{
				{
					Timestamp:      time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC),
					CPUPercent:     60,
					MemoryMiB:      2048,
					DiskMiB:        1024,
					DurationSec:    3600,
					EstimatedWatts: 50,
					EnergyMethod:   "host-tdp-linear-estimate",
				},
			},
		},
		{
			TaskID:               "task-2",
			Category:             CategoryFeature,
			Attempts:             3,
			FailedAttempts:       2,
			Accepted:             true,
			CorrectionRounds:     2,
			ModelCalls:           5,
			FailedModelCalls:     2,
			InputTokens:          5000,
			OutputTokens:         2000,
			BaselineHumanMinutes: 80,
			BaselineSource:       BaselineEstimated, // triggers automatic estimated-baseline disclosure!
			Costs: CostBreakdown{
				VariableModelUSD:   7,
				VariableCIInfraUSD: 2,
				HumanActiveMinutes: 40,
				HumanReviewMinutes: 30,
			},
		},
		{
			TaskID:               "task-3",
			Category:             CategoryRefactor,
			Attempts:             2,
			FailedAttempts:       2,
			Accepted:             false,
			CorrectionRounds:     3,
			ModelCalls:           6,
			FailedModelCalls:     4,
			InputTokens:          9000,
			OutputTokens:         3000,
			BaselineHumanMinutes: 60,
			BaselineSource:       BaselineMeasured,
			Costs: CostBreakdown{
				VariableModelUSD:   8,
				VariableCIInfraUSD: 4,
				HumanActiveMinutes: 50,
				HumanReviewMinutes: 50,
			},
		},
		{
			TaskID:               "task-4",
			Category:             CategoryAmbiguous,
			Attempts:             1,
			FailedAttempts:       0,
			Accepted:             false,
			EscalatedCorrectly:   true,
			ModelCalls:           1,
			InputTokens:          1000,
			OutputTokens:         300,
			BaselineHumanMinutes: 40,
			BaselineSource:       BaselineMeasured,
			Costs: CostBreakdown{
				VariableModelUSD:   2,
				VariableCIInfraUSD: 1,
				HumanActiveMinutes: 10,
				HumanReviewMinutes: 20,
			},
		},
	}
	for _, r := range records {
		if err := c.UpsertTask(r); err != nil {
			t.Fatalf("UpsertTask(%s) failed: %v", r.TaskID, err)
		}
	}

	report, err := BuildReport(c, ReportOptions{
		BenchmarkComplete:             true,
		BudgetPolicy:                  Phase0BenchmarkBudgetPolicy(),
		ReconciledWithProviderInvoice: false,
		GeneratedAt:                   time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("BuildReport failed: %v", err)
	}

	if report.TotalTasks != 4 || report.ImplementableTasks != 3 || report.SpecialCaseTasks != 1 {
		t.Fatalf("task counts = (%d, %d, %d), want (4, 3, 1)", report.TotalTasks, report.ImplementableTasks, report.SpecialCaseTasks)
	}
	if report.AcceptedTasks != 2 || report.AcceptedWithinCorrectionLimit != 2 || report.SpecialCasesEscalatedCorrectly != 1 {
		t.Fatalf("quality counts = (%d, %d, %d), want (2, 2, 1)",
			report.AcceptedTasks, report.AcceptedWithinCorrectionLimit, report.SpecialCasesEscalatedCorrectly)
	}
	if report.TotalAttempts != 7 || report.FailedAttempts != 4 {
		t.Fatalf("attempts = %d failed = %d, want 7 and 4", report.TotalAttempts, report.FailedAttempts)
	}
	if report.TotalExternalVariableUSD != model.CostUSD(30) || report.SubscriptionUSD != model.CostUSD(20) || report.TotalDirectCostUSD != model.CostUSD(50) {
		t.Fatalf("costs external=%v sub=%v direct=%v, want 30, 20, 50",
			report.TotalExternalVariableUSD, report.SubscriptionUSD, report.TotalDirectCostUSD)
	}
	if !report.CostPerAcceptedTaskAvailable || report.CostPerAcceptedTaskUSD != model.CostUSD(25) {
		t.Fatalf("CostPerAcceptedTaskUSD = %v (avail=%v), want 25 (true)", report.CostPerAcceptedTaskUSD, report.CostPerAcceptedTaskAvailable)
	}
	if !report.MedianReviewAvailable || report.MedianReviewMinutes != 25.0 || !report.MeetsMedianReviewThreshold {
		t.Fatalf("MedianReviewMinutes = %v (avail=%v meets=%v), want 25.0 (true, true)",
			report.MedianReviewMinutes, report.MedianReviewAvailable, report.MeetsMedianReviewThreshold)
	}
	if !report.ActiveTimeReductionAvailable || math.Abs(report.ActiveHumanTimeReductionPct-50.0) > 1e-9 || !report.MeetsActiveTimeReductionThreshold {
		t.Fatalf("ActiveHumanTimeReductionPct = %v (avail=%v meets=%v), want 50.0 (true, true)",
			report.ActiveHumanTimeReductionPct, report.ActiveTimeReductionAvailable, report.MeetsActiveTimeReductionThreshold)
	}
	if !report.HasEstimatedBaselines || report.EstimatedBaselineCount != 1 {
		t.Fatalf("estimated baselines = (%v, %d), want (true, 1)", report.HasEstimatedBaselines, report.EstimatedBaselineCount)
	}
	if math.Abs(report.EstimatedEnergyKWh-0.05) > 1e-12 {
		t.Fatalf("EstimatedEnergyKWh = %v, want 0.05", report.EstimatedEnergyKWh)
	}

	joined := strings.ToLower(strings.Join(report.Disclosures, "\n"))
	if !strings.Contains(joined, "estimated") {
		t.Fatalf("expected automatic disclosure for estimated baseline, got:\n%s", joined)
	}
	if !strings.Contains(joined, "hardware") {
		t.Fatalf("expected hardware assumption disclosure, got:\n%s", joined)
	}

	// Render Markdown & round-trip JSON.
	md := RenderMarkdown(report)
	for _, snippet := range []string{
		"# Fragua Economy & Telemetry Report",
		"$25.000000",
		"25.00 min",
		"50.00%",
		"host-tdp-linear-estimate",
		"Disclosures",
	} {
		if !strings.Contains(md, snippet) {
			t.Fatalf("expected markdown to contain %q, got:\n%s", snippet, md)
		}
	}

	raw, err := MarshalJSON(report)
	if err != nil {
		t.Fatalf("MarshalJSON failed: %v", err)
	}
	var decoded EconomyReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal round-trip failed: %v", err)
	}
	if decoded.CostPerAcceptedTaskUSD != report.CostPerAcceptedTaskUSD || decoded.MedianReviewMinutes != report.MedianReviewMinutes {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, report)
	}
}

func TestBuildReportOddMedianThresholdFailureAndZeroBaseline(t *testing.T) {
	t.Parallel()

	c := NewCollector()
	// Odd count (3 tasks), review minutes [15, 35, 45] -> exact median = 35.0 (> 30 min -> fails threshold)
	// Baseline minutes all 0 -> ActiveTimeReductionAvailable=false, PartialData=true, no NaN/Inf.
	for i, rev := range []float64{45, 15, 35} {
		_ = c.UpsertTask(TaskRecord{
			TaskID:               "task-" + string(rune('a'+i)),
			Category:             CategoryBug,
			Attempts:             1,
			Accepted:             true,
			BaselineHumanMinutes: 0,
			BaselineSource:       BaselineMeasured,
			Costs: CostBreakdown{
				VariableModelUSD:   1.0,
				HumanActiveMinutes: 20,
				HumanReviewMinutes: rev,
				HumanHourlyRateUSD: 60,
			},
		})
	}

	report, err := BuildReport(c, ReportOptions{
		BenchmarkComplete: true,
	})
	if err != nil {
		t.Fatalf("BuildReport failed: %v", err)
	}
	if report.MedianReviewMinutes != 35.0 || report.MeetsMedianReviewThreshold {
		t.Fatalf("odd median = %v (meets=%v), want 35.0 (false)", report.MedianReviewMinutes, report.MeetsMedianReviewThreshold)
	}
	if report.ActiveTimeReductionAvailable || report.ActiveHumanTimeReductionPct != 0 || !report.PartialData {
		t.Fatalf("expected unavailable active time reduction and PartialData=true for 0 baseline, got %+v", report)
	}
	if !report.HasHumanHourlyRate || math.Abs(float64(report.HumanLaborCostUSD)-60.0) > 1e-9 {
		t.Fatalf("HumanLaborCostUSD = %v (hasRate=%v), want 60.0 (true)", report.HumanLaborCostUSD, report.HasHumanHourlyRate)
	}
}

func TestBuildReportRejectsNilCollectorAndInvalidPolicy(t *testing.T) {
	t.Parallel()

	if _, err := BuildReport(nil, ReportOptions{}); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for nil collector, got %v", err)
	}

	c := NewCollector()
	_, err := BuildReport(c, ReportOptions{
		BudgetPolicy: BudgetPolicy{Stage1CapUSD: 200, ReviewThresholdUSD: 100, CeilingUSD: 350, AuthorizedLimitUSD: 100},
	})
	if !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for invalid policy, got %v", err)
	}
}

func TestBuildReportEmptyCollectorAndPartialEnergyDisclosures(t *testing.T) {
	t.Parallel()

	empty := NewCollector()
	rep, err := BuildReport(empty, ReportOptions{})
	if err != nil {
		t.Fatalf("BuildReport(empty) failed: %v", err)
	}
	if !rep.PartialData || rep.MedianReviewAvailable || rep.CostPerAcceptedTaskAvailable || rep.ActiveTimeReductionAvailable {
		t.Fatalf("unexpected empty report flags: %+v", rep)
	}
	md := RenderMarkdown(rep)
	if !strings.Contains(md, "N/A (0 tasks)") || !strings.Contains(md, "N/A (0 baseline minutes)") {
		t.Fatalf("expected N/A lines for empty report markdown, got:\n%s", md)
	}

	c := NewCollector()
	_ = c.UpsertTask(TaskRecord{
		TaskID:               "task-hw-energy",
		Category:             CategoryBug,
		Attempts:             1,
		Accepted:             true,
		BaselineHumanMinutes: 60,
		BaselineSource:       BaselineMeasured,
		Costs: CostBreakdown{
			VariableModelUSD:   2,
			HumanActiveMinutes: 30,
			HumanReviewMinutes: 10,
			HardwareAssumed:    true,
		},
		Resources: []ResourceSample{
			{DurationSec: 60, CPUPercent: 10, MemoryMiB: 256, DiskMiB: 128}, // no EnergyMethod -> partial energy!
		},
	})
	rep2, err := BuildReport(c, ReportOptions{BenchmarkComplete: true, ReconciledWithProviderInvoice: true})
	if err != nil {
		t.Fatalf("BuildReport failed: %v", err)
	}
	if !rep2.PartialData || !rep2.EnergyEstimatePartial || !rep2.HardwareAssumed {
		t.Fatalf("expected PartialData=true, EnergyEstimatePartial=true, HardwareAssumed=true, got %+v", rep2)
	}
	joined := strings.ToLower(strings.Join(rep2.Disclosures, "\n"))
	if !strings.Contains(joined, "hardware_assumed=true") || !strings.Contains(joined, "not silently estimated") {
		t.Fatalf("expected hardware_assumed=true and energy method disclosures, got:\n%s", joined)
	}
}

