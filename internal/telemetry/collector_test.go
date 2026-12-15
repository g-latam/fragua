package telemetry

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/model"
)

func TestCollectorTracksAllAttemptsCostsAndLedgerIngestion(t *testing.T) {
	t.Parallel()

	c := NewCollector()

	err := c.UpsertTask(TaskRecord{
		TaskID:               "task-01",
		Category:             CategoryBug,
		BaselineHumanMinutes: 60,
		BaselineSource:       BaselineMeasured,
	})
	if err != nil {
		t.Fatalf("UpsertTask failed: %v", err)
	}

	// Track both failed and successful attempts.
	if err := c.RecordAttempt("task-01", false); err != nil {
		t.Fatalf("RecordAttempt(false) failed: %v", err)
	}
	if err := c.RecordAttempt("task-01", true); err != nil {
		t.Fatalf("RecordAttempt(true) failed: %v", err)
	}

	// Build a real model.Ledger with one successful call and one failed call that still billed tokens.
	pricing := model.PricingTable{
		"gpt-test": {InputPerMillionUSD: 2.0, OutputPerMillionUSD: 8.0},
	}
	ledger, err := model.NewLedger(model.DefaultBudgetPolicy(), pricing)
	if err != nil {
		t.Fatalf("model.NewLedger failed: %v", err)
	}
	if _, err := ledger.Record("openai", "gpt-test", model.Usage{InputTokens: 500_000, OutputTokens: 125_000}, nil); err != nil {
		t.Fatalf("ledger.Record success failed: %v", err)
	}
	if _, err := ledger.Record("openai", "gpt-test", model.Usage{InputTokens: 250_000, OutputTokens: 0}, model.ErrTimeout); err != nil {
		t.Fatalf("ledger.Record failed call failed: %v", err)
	}

	snap := ledger.Snapshot()
	if err := c.IngestModelLedger("task-01", snap); err != nil {
		t.Fatalf("IngestModelLedger failed: %v", err)
	}

	// Also record a direct model call, CI/infra cost, subscription cost, human time, resource sample, and outcome.
	if err := c.RecordModelCall("task-01", 1000, 500, 0.25, true); err != nil {
		t.Fatalf("RecordModelCall failed: %v", err)
	}
	if err := c.RecordCIInfraCost("task-01", 1.50); err != nil {
		t.Fatalf("RecordCIInfraCost failed: %v", err)
	}
	if err := c.RecordSubscriptionCost("task-01", 5.00); err != nil {
		t.Fatalf("RecordSubscriptionCost failed: %v", err)
	}
	if err := c.RecordHumanTime("task-01", 25, 10, 0); err != nil {
		t.Fatalf("RecordHumanTime failed: %v", err)
	}
	if err := c.RecordResourceSample("task-01", ResourceSample{
		Timestamp:      time.Date(2026, 12, 15, 2, 10, 0, 0, time.UTC),
		CPUPercent:     55.0,
		MemoryMiB:      2048,
		DiskMiB:        1024,
		DurationSec:    180,
		EstimatedWatts: 20.0,
		EnergyMethod:   "host-tdp-linear-estimate",
	}); err != nil {
		t.Fatalf("RecordResourceSample failed: %v", err)
	}
	if err := c.SetTaskOutcome("task-01", true, 1, false); err != nil {
		t.Fatalf("SetTaskOutcome failed: %v", err)
	}

	got, ok := c.GetTask("task-01")
	if !ok {
		t.Fatalf("expected task-01 to exist")
	}
	if got.Attempts != 2 || got.FailedAttempts != 1 {
		t.Fatalf("attempts=%d failed=%d, want 2 and 1", got.Attempts, got.FailedAttempts)
	}
	if got.ModelCalls != 3 || got.FailedModelCalls != 1 {
		t.Fatalf("modelCalls=%d failedModelCalls=%d, want 3 and 1", got.ModelCalls, got.FailedModelCalls)
	}
	if got.InputTokens != 751_000 || got.OutputTokens != 125_500 {
		t.Fatalf("tokens in=%d out=%d, want 751000 and 125500", got.InputTokens, got.OutputTokens)
	}
	// Ledger cost: (0.5M*2 + 0.125M*8) = 2.0 + (0.25M*2) = 0.5 => 2.50, plus direct 0.25 => 2.75.
	if math.Abs(float64(got.Costs.VariableModelUSD)-2.75) > 1e-9 {
		t.Fatalf("VariableModelUSD = %v, want 2.75", got.Costs.VariableModelUSD)
	}
	if got.Costs.VariableCIInfraUSD != 1.50 || got.Costs.SubscriptionUSD != 5.00 {
		t.Fatalf("CI=%v Sub=%v, want 1.50 and 5.00", got.Costs.VariableCIInfraUSD, got.Costs.SubscriptionUSD)
	}
	if got.Costs.HumanActiveMinutes != 25 || got.Costs.HumanReviewMinutes != 10 {
		t.Fatalf("Human active=%v review=%v, want 25 and 10", got.Costs.HumanActiveMinutes, got.Costs.HumanReviewMinutes)
	}
	if !got.Accepted || got.CorrectionRounds != 1 {
		t.Fatalf("Accepted=%v CorrectionRounds=%d, want true and 1", got.Accepted, got.CorrectionRounds)
	}
	if len(got.Resources) != 1 {
		t.Fatalf("len(Resources) = %d, want 1", len(got.Resources))
	}

	// Mutating returned defensive copy must not affect internal state.
	got.Resources[0].CPUPercent = 999
	fresh, _ := c.GetTask("task-01")
	if fresh.Resources[0].CPUPercent != 55.0 {
		t.Fatalf("internal resource slice was mutated via returned copy")
	}
}

func TestCollectorRejectsUnknownTaskAndInvalidInputs(t *testing.T) {
	t.Parallel()

	c := NewCollector()
	_ = c.UpsertTask(TaskRecord{
		TaskID:               "task-01",
		Category:             CategoryFeature,
		BaselineHumanMinutes: 30,
		BaselineSource:       BaselineEstimated,
	})

	if err := c.RecordAttempt("missing", true); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound, got %v", err)
	}
	if err := c.RecordModelCall("missing", 10, 10, 0.01, true); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound, got %v", err)
	}
	if err := c.RecordModelCall("task-01", -1, 10, 0.01, true); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for negative tokens, got %v", err)
	}
	if err := c.RecordModelCall("task-01", 10, 10, model.CostUSD(math.NaN()), true); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for NaN cost, got %v", err)
	}
	if err := c.RecordCIInfraCost("task-01", -0.5); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for negative CI cost, got %v", err)
	}
	if err := c.RecordSubscriptionCost("task-01", model.CostUSD(math.Inf(1))); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for Inf subscription cost, got %v", err)
	}
	if err := c.RecordHumanTime("task-01", -1, 5, 0); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for negative active minutes, got %v", err)
	}
	if err := c.RecordResourceSample("task-01", ResourceSample{DurationSec: 30, EstimatedWatts: 12}); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for undeclared energy method, got %v", err)
	}
	if err := c.SetTaskOutcome("task-01", true, -1, false); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for negative correction rounds, got %v", err)
	}
	if err := c.SetPendingExternalUSD(-1); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for negative pending USD, got %v", err)
	}
	if err := c.IngestModelLedger("task-01", model.LedgerSnapshot{TotalCalls: 1, FailedCalls: 2}); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for failed > total calls, got %v", err)
	}
	if err := c.IngestModelLedger("task-01", model.LedgerSnapshot{TotalCostUSD: model.CostUSD(math.NaN())}); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for NaN ledger cost, got %v", err)
	}
}

func TestCollectorConcurrentSafety(t *testing.T) {
	t.Parallel()

	c := NewCollector()
	if err := c.UpsertTask(TaskRecord{
		TaskID:               "task-race",
		Category:             CategoryRefactor,
		BaselineHumanMinutes: 90,
		BaselineSource:       BaselineMeasured,
	}); err != nil {
		t.Fatalf("UpsertTask failed: %v", err)
	}

	const workers = 12
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			_ = c.RecordAttempt("task-race", i%2 == 0)
			_ = c.RecordModelCall("task-race", 100, 50, 0.10, i%3 != 0)
			_ = c.RecordCIInfraCost("task-race", 0.05)
			_ = c.RecordHumanTime("task-race", 1.0, 0.5, 0)
			_ = c.RecordResourceSample("task-race", ResourceSample{
				Timestamp:   time.Now().UTC(),
				CPUPercent:  25,
				MemoryMiB:   512,
				DiskMiB:     256,
				DurationSec: 10,
			})
			_, _ = c.EvaluateBudget(DefaultStage1BudgetPolicy())
			_ = c.Snapshot()
		}()
	}
	wg.Wait()

	rec, ok := c.GetTask("task-race")
	if !ok {
		t.Fatalf("expected task-race")
	}
	if rec.Attempts != workers {
		t.Fatalf("Attempts = %d, want %d", rec.Attempts, workers)
	}
	if rec.ModelCalls != workers {
		t.Fatalf("ModelCalls = %d, want %d", rec.ModelCalls, workers)
	}
	if len(rec.Resources) != workers {
		t.Fatalf("len(Resources) = %d, want %d", len(rec.Resources), workers)
	}
}

func TestCollectorSaveAndLoadJSONAtomic(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "telemetry.json")

	c := NewCollector()
	_ = c.UpsertTask(TaskRecord{
		TaskID:               "task-b",
		Category:             CategoryAmbiguous,
		Attempts:             1,
		EscalatedCorrectly:   true,
		BaselineHumanMinutes: 20,
		BaselineSource:       BaselineEstimated,
		Costs:                CostBreakdown{VariableModelUSD: 0.15, HumanActiveMinutes: 8, HumanReviewMinutes: 5},
	})
	_ = c.UpsertTask(TaskRecord{
		TaskID:               "task-a",
		Category:             CategoryBug,
		Attempts:             2,
		FailedAttempts:       1,
		Accepted:             true,
		CorrectionRounds:     1,
		BaselineHumanMinutes: 50,
		BaselineSource:       BaselineMeasured,
		Costs:                CostBreakdown{SubscriptionUSD: 10, VariableModelUSD: 1.25, VariableCIInfraUSD: 0.40, HumanActiveMinutes: 15, HumanReviewMinutes: 10},
		Resources: []ResourceSample{
			{
				Timestamp:      time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC),
				CPUPercent:     40,
				MemoryMiB:      1536,
				DiskMiB:        512,
				DurationSec:    360,
				EstimatedWatts: 25,
				EnergyMethod:   "host-tdp-linear-estimate",
			},
		},
	})
	if err := c.SetPendingExternalUSD(3.50); err != nil {
		t.Fatalf("SetPendingExternalUSD failed: %v", err)
	}

	if err := c.SaveJSON(path); err != nil {
		t.Fatalf("SaveJSON failed: %v", err)
	}

	// Ensure no temporary files remain in the target directory.
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "telemetry.json" {
		t.Fatalf("expected only telemetry.json after atomic save, found %v", entries)
	}

	loaded, err := LoadJSON(path)
	if err != nil {
		t.Fatalf("LoadJSON failed: %v", err)
	}

	if loaded.PendingExternalUSD() != 3.50 {
		t.Fatalf("PendingExternalUSD = %v, want 3.50", loaded.PendingExternalUSD())
	}

	tasks := loaded.Tasks()
	if len(tasks) != 2 || tasks[0].TaskID != "task-a" || tasks[1].TaskID != "task-b" {
		t.Fatalf("expected deterministically sorted [task-a, task-b], got %+v", tasks)
	}
	if !reflect.DeepEqual(tasks[0], c.Tasks()[0]) || !reflect.DeepEqual(tasks[1], c.Tasks()[1]) {
		t.Fatalf("round-trip mismatch:\n got: %+v\nwant: %+v", tasks, c.Tasks())
	}

	// Corrupt / invalid persisted JSON must be rejected.
	badPath := filepath.Join(dir, "invalid.json")
	if err := os.WriteFile(badPath, []byte(`{"tasks":[{"task_id":"t1","category":"bug","baseline_source":""}]}`), 0o600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if _, err := LoadJSON(badPath); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for invalid task in JSON, got %v", err)
	}

	dupPath := filepath.Join(dir, "dup.json")
	if err := os.WriteFile(dupPath, []byte(`{"tasks":[{"task_id":"t1","category":"bug","baseline_source":"measured"},{"task_id":"t1","category":"bug","baseline_source":"measured"}]}`), 0o600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if _, err := LoadJSON(dupPath); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for duplicate task_id, got %v", err)
	}
}

func TestEvaluateBudgetThresholdsAndPendingCharges(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name               string
		policy             BudgetPolicy
		modelUSD           model.CostUSD
		ciUSD              model.CostUSD
		collectorPending   model.CostUSD
		wantAlert          BudgetAlertLevel
		wantAllowNewRuns   bool
		wantReviewRequired bool
	}{
		{
			name:               "stage1 ok",
			policy:             DefaultStage1BudgetPolicy(),
			modelUSD:           40,
			ciUSD:              10,
			collectorPending:   5,
			wantAlert:          BudgetAlertOK,
			wantAllowNewRuns:   true,
			wantReviewRequired: false,
		},
		{
			name:               "stage1 cap reached including pending",
			policy:             DefaultStage1BudgetPolicy(),
			modelUSD:           70,
			ciUSD:              20,
			collectorPending:   10,
			wantAlert:          BudgetAlertStage1CapReached,
			wantAllowNewRuns:   false,
			wantReviewRequired: false,
		},
		{
			name:               "stage1 over authorized limit",
			policy:             DefaultStage1BudgetPolicy(),
			modelUSD:           95,
			ciUSD:              10,
			collectorPending:   5,
			wantAlert:          BudgetAlertOverAuthorizedLimit,
			wantAllowNewRuns:   false,
			wantReviewRequired: false,
		},
		{
			name:               "benchmark passes stage1 cap still allowed",
			policy:             Phase0BenchmarkBudgetPolicy(),
			modelUSD:           80,
			ciUSD:              25,
			collectorPending:   0,
			wantAlert:          BudgetAlertStage1CapReached,
			wantAllowNewRuns:   true,
			wantReviewRequired: false,
		},
		{
			name:               "benchmark reaches USD 250 mandatory review threshold",
			policy:             Phase0BenchmarkBudgetPolicy(),
			modelUSD:           160,
			ciUSD:              80,
			collectorPending:   10,
			wantAlert:          BudgetAlertReviewThreshold,
			wantAllowNewRuns:   true,
			wantReviewRequired: true,
		},
		{
			name:               "benchmark reaches USD 350 phase 0 ceiling",
			policy:             Phase0BenchmarkBudgetPolicy(),
			modelUSD:           200,
			ciUSD:              140,
			collectorPending:   10,
			wantAlert:          BudgetAlertCeilingReached,
			wantAllowNewRuns:   false,
			wantReviewRequired: true,
		},
		{
			name:               "benchmark exceeds USD 350 ceiling",
			policy:             Phase0BenchmarkBudgetPolicy(),
			modelUSD:           210,
			ciUSD:              140,
			collectorPending:   5,
			wantAlert:          BudgetAlertOverAuthorizedLimit,
			wantAllowNewRuns:   false,
			wantReviewRequired: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewCollector()
			_ = c.UpsertTask(TaskRecord{
				TaskID:         "task-budget",
				Category:       CategoryBug,
				BaselineSource: BaselineMeasured,
				Costs: CostBreakdown{
					SubscriptionUSD:    500, // subscriptions must NOT count toward external variable spend
					VariableModelUSD:   tc.modelUSD,
					VariableCIInfraUSD: tc.ciUSD,
				},
			})
			_ = c.SetPendingExternalUSD(tc.collectorPending)

			status, err := c.EvaluateBudget(tc.policy)
			if err != nil {
				t.Fatalf("EvaluateBudget failed: %v", err)
			}
			if status.AlertLevel != tc.wantAlert {
				t.Fatalf("AlertLevel = %q, want %q", status.AlertLevel, tc.wantAlert)
			}
			if status.AllowNewRuns != tc.wantAllowNewRuns {
				t.Fatalf("AllowNewRuns = %v, want %v", status.AllowNewRuns, tc.wantAllowNewRuns)
			}
			if status.ReviewRequired != tc.wantReviewRequired {
				t.Fatalf("ReviewRequired = %v, want %v", status.ReviewRequired, tc.wantReviewRequired)
			}
			wantEffective := tc.modelUSD + tc.ciUSD + tc.collectorPending + tc.policy.PendingExternalUSD
			if status.EffectiveExternalUSD != wantEffective {
				t.Fatalf("EffectiveExternalUSD = %v, want %v", status.EffectiveExternalUSD, wantEffective)
			}
			if !strings.Contains(strings.ToLower(status.BillingCaveat), "invoice") ||
				!strings.Contains(strings.ToLower(status.BillingCaveat), "cutoff") {
				t.Fatalf("BillingCaveat must explicitly mention cutoff limitation and invoice reconciliation, got %q", status.BillingCaveat)
			}
		})
	}

	// Invalid policy must fail validation.
	c := NewCollector()
	badPolicy := BudgetPolicy{Stage1CapUSD: 100, ReviewThresholdUSD: 250, CeilingUSD: 350, AuthorizedLimitUSD: 400}
	if _, err := c.EvaluateBudget(badPolicy); !errors.Is(err, ErrInvalidTelemetry) {
		t.Fatalf("expected ErrInvalidTelemetry for authorized > ceiling, got %v", err)
	}
}

func TestEstimateEnergyKWh(t *testing.T) {
	t.Parallel()

	// Empty slice
	kwh, methods, partial := EstimateEnergyKWh(nil)
	if kwh != 0 || len(methods) != 0 || partial {
		t.Fatalf("empty samples = (%v, %v, %v), want (0, nil, false)", kwh, methods, partial)
	}

	// All samples declare method:
	// Sample 1: 100W * 3600s = 0.1 kWh
	// Sample 2: 50W * 1800s = 0.025 kWh
	// Total = 0.125 kWh
	fullSamples := []ResourceSample{
		{DurationSec: 3600, EstimatedWatts: 100, EnergyMethod: "powermetrics-pkg-power"},
		{DurationSec: 1800, EstimatedWatts: 50, EnergyMethod: "host-tdp-linear-estimate"},
		{DurationSec: 0, EstimatedWatts: 0, EnergyMethod: "powermetrics-pkg-power"},
	}
	kwh, methods, partial = EstimateEnergyKWh(fullSamples)
	if math.Abs(kwh-0.125) > 1e-12 {
		t.Fatalf("kwh = %v, want 0.125", kwh)
	}
	wantMethods := []string{"host-tdp-linear-estimate", "powermetrics-pkg-power"}
	if !reflect.DeepEqual(methods, wantMethods) {
		t.Fatalf("methods = %v, want %v", methods, wantMethods)
	}
	if partial {
		t.Fatalf("expected partial=false when all samples declare an EnergyMethod")
	}

	// Mixed samples: one sample lacks EnergyMethod (even if watts > 0) -> must be ignored and partial=true.
	mixedSamples := []ResourceSample{
		{DurationSec: 3600, EstimatedWatts: 100, EnergyMethod: "host-tdp-linear-estimate"},
		{DurationSec: 3600, EstimatedWatts: 500, EnergyMethod: ""}, // must NOT be silently included!
		{DurationSec: 1800, EstimatedWatts: 0, EnergyMethod: "   "},
	}
	kwh, methods, partial = EstimateEnergyKWh(mixedSamples)
	if math.Abs(kwh-0.1) > 1e-12 {
		t.Fatalf("mixed kwh = %v, want 0.1 (undeclared sample excluded)", kwh)
	}
	if !reflect.DeepEqual(methods, []string{"host-tdp-linear-estimate"}) {
		t.Fatalf("mixed methods = %v, want [host-tdp-linear-estimate]", methods)
	}
	if !partial {
		t.Fatalf("expected partial=true when any sample lacks a declared EnergyMethod")
	}
}
