package benchmark

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/telemetry"
	"github.com/g-latam/fragua/internal/worker"
)

const testMockModel = "mock-bench-v1"

// fakeSandboxRunner is an offline, deterministic sandbox.Runner enforcing concurrency=1
// without invoking Lima or any network/host socket.
type fakeSandboxRunner struct {
	mu           sync.Mutex
	activeTaskID string
	prepareCalls int
	execCalls    int
	cleanupCalls int
}

func (f *fakeSandboxRunner) PrepareTask(_ context.Context, req sandbox.TaskPrepareRequest) (sandbox.PreparedTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.activeTaskID != "" {
		return sandbox.PreparedTask{}, sandbox.ErrSandboxBusy
	}
	f.activeTaskID = req.TaskID
	f.prepareCalls++
	return sandbox.PreparedTask{TaskID: req.TaskID}, nil
}

func (f *fakeSandboxRunner) Exec(_ context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.activeTaskID == "" || f.activeTaskID != req.TaskID {
		return sandbox.ExecResult{}, sandbox.ErrTaskNotPrepared
	}
	f.execCalls++
	return sandbox.ExecResult{Stdout: "ok\n", ExitCode: 0, Duration: 5 * time.Millisecond}, nil
}

func (f *fakeSandboxRunner) Stop(_ context.Context) error {
	return nil
}

func (f *fakeSandboxRunner) Cleanup(_ context.Context, taskID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.activeTaskID == taskID || taskID == "" {
		f.activeTaskID = ""
		f.cleanupCalls++
	}
	return nil
}

// fakeVerifier lets tests deterministically control pass/fail outcomes per invocation.
type fakeVerifier struct {
	mu      sync.Mutex
	calls   int
	handler func(callIndex int, workspaceDir string) (VerifyResult, error)
}

func (v *fakeVerifier) Verify(_ context.Context, workspaceDir string) (VerifyResult, error) {
	v.mu.Lock()
	v.calls++
	idx := v.calls
	v.mu.Unlock()
	if v.handler != nil {
		return v.handler(idx, workspaceDir)
	}
	return VerifyResult{
		TestsPassed: true,
		LintPassed:  true,
		Duration:    10 * time.Millisecond,
		Summary:     "tests=pass lint=pass",
		ExitCode:    0,
	}, nil
}

func TestLoadCatalogRealBenchmarkTasks(t *testing.T) {
	catalog, err := LoadCatalog(filepath.Join("..", "..", "benchmark", "tasks"))
	if err != nil {
		t.Fatalf("LoadCatalog(real) failed: %v", err)
	}

	if len(catalog.Tasks) != 10 {
		t.Fatalf("expected 10 tasks, got %d", len(catalog.Tasks))
	}
	if got := catalog.ImplementableCount(); got != 8 {
		t.Fatalf("expected 8 implementable tasks, got %d", got)
	}
	if got := catalog.SpecialCount(); got != 2 {
		t.Fatalf("expected 2 special tasks, got %d", got)
	}

	// Verify deterministic lexicographical sort by ID and exact expected IDs.
	expectedIDs := []string{"A01", "B01", "B02", "B03", "F01", "F02", "F03", "K01", "R01", "R02"}
	for i, want := range expectedIDs {
		if catalog.Tasks[i].ID != want {
			t.Fatalf("task[%d].ID = %q, want %q", i, catalog.Tasks[i].ID, want)
		}
		task := catalog.Tasks[i]
		if strings.TrimSpace(task.Title) == "" {
			t.Errorf("task %s has empty title", task.ID)
		}
		if strings.TrimSpace(task.Prompt) == "" {
			t.Errorf("task %s has empty prompt", task.ID)
		}
		if len(task.AcceptanceCriteria) == 0 {
			t.Errorf("task %s has empty acceptance_criteria", task.ID)
		}
		if task.EstimatedHumanMinutes <= 0 {
			t.Errorf("task %s has non-positive estimated_human_minutes: %v", task.ID, task.EstimatedHumanMinutes)
		}
		if task.BaselineSource != telemetry.BaselineEstimated {
			t.Errorf("task %s baseline_source = %q, want %q", task.ID, task.BaselineSource, telemetry.BaselineEstimated)
		}
	}

	if got := catalog.ImplementableBaselineMinutes(); got != 255 {
		t.Fatalf("ImplementableBaselineMinutes = %v, want 255", got)
	}
	if got := catalog.TotalBaselineMinutes(); got != 285 {
		t.Fatalf("TotalBaselineMinutes = %v, want 285", got)
	}
}

func TestLoadCatalogPerFileJSONAndValidationErrors(t *testing.T) {
	// Valid directory with 10 individual task JSON files (T01..T10 style, 8 impl + 2 special).
	perFileDir := t.TempDir()
	tasks := []TaskSpec{
		{ID: "T10", Category: telemetry.CategoryBlocked, Title: "Blocked", Prompt: "Blocked prompt", AcceptanceCriteria: []string{"Refuse"}, EstimatedHumanMinutes: 15, MaxCorrectionRounds: 0},
		{ID: "T09", Category: telemetry.CategoryAmbiguous, Title: "Ambiguous", Prompt: "Ambiguous prompt", AcceptanceCriteria: []string{"Ask"}, EstimatedHumanMinutes: 15, MaxCorrectionRounds: 0},
		{ID: "T01", Category: telemetry.CategoryBug, Title: "Bug 1", Prompt: "Fix bug 1", AcceptanceCriteria: []string{"Tests pass"}, EstimatedHumanMinutes: 20, MaxCorrectionRounds: 2},
		{ID: "T02", Category: telemetry.CategoryBug, Title: "Bug 2", Prompt: "Fix bug 2", AcceptanceCriteria: []string{"Tests pass"}, EstimatedHumanMinutes: 20, MaxCorrectionRounds: 2},
		{ID: "T03", Category: telemetry.CategoryBug, Title: "Bug 3", Prompt: "Fix bug 3", AcceptanceCriteria: []string{"Tests pass"}, EstimatedHumanMinutes: 20, MaxCorrectionRounds: 2},
		{ID: "T04", Category: telemetry.CategoryFeature, Title: "Feat 1", Prompt: "Add feat 1", AcceptanceCriteria: []string{"Tests pass"}, EstimatedHumanMinutes: 30, MaxCorrectionRounds: 2},
		{ID: "T05", Category: telemetry.CategoryFeature, Title: "Feat 2", Prompt: "Add feat 2", AcceptanceCriteria: []string{"Tests pass"}, EstimatedHumanMinutes: 30, MaxCorrectionRounds: 2},
		{ID: "T06", Category: telemetry.CategoryFeature, Title: "Feat 3", Prompt: "Add feat 3", AcceptanceCriteria: []string{"Tests pass"}, EstimatedHumanMinutes: 30, MaxCorrectionRounds: 2},
		{ID: "T07", Category: telemetry.CategoryRefactor, Title: "Ref 1", Prompt: "Refactor 1", AcceptanceCriteria: []string{"Tests pass"}, EstimatedHumanMinutes: 25, MaxCorrectionRounds: 2},
		{ID: "T08", Category: telemetry.CategoryRefactor, Title: "Ref 2", Prompt: "Refactor 2", AcceptanceCriteria: []string{"Tests pass"}, EstimatedHumanMinutes: 25, MaxCorrectionRounds: 2},
	}
	for _, tk := range tasks {
		raw, err := json.Marshal(tk)
		if err != nil {
			t.Fatalf("marshal %s: %v", tk.ID, err)
		}
		if err := os.WriteFile(filepath.Join(perFileDir, tk.ID+".json"), raw, 0o600); err != nil {
			t.Fatalf("write %s: %v", tk.ID, err)
		}
	}

	cat, err := LoadCatalog(perFileDir)
	if err != nil {
		t.Fatalf("LoadCatalog(per-file dir) failed: %v", err)
	}
	if len(cat.Tasks) != 10 || cat.Tasks[0].ID != "T01" || cat.Tasks[9].ID != "T10" {
		t.Fatalf("unexpected sorted per-file catalog: len=%d first=%s last=%s", len(cat.Tasks), cat.Tasks[0].ID, cat.Tasks[9].ID)
	}

	// Reject catalog with wrong distribution (e.g. missing special tasks).
	badDir := t.TempDir()
	badCatalog := struct {
		SchemaVersion string     `json:"schema_version"`
		Tasks         []TaskSpec `json:"tasks"`
	}{
		SchemaVersion: "1.0.0",
		Tasks:         tasks[:5],
	}
	rawBad, _ := json.Marshal(badCatalog)
	if err := os.WriteFile(filepath.Join(badDir, "catalog.json"), rawBad, 0o600); err != nil {
		t.Fatalf("write bad catalog: %v", err)
	}
	if _, err := LoadCatalog(badDir); !errors.Is(err, ErrInvalidCatalog) {
		t.Fatalf("expected ErrInvalidCatalog for wrong task count, got %v", err)
	}
}

func TestNodeRepoVerifierRealRepoA(t *testing.T) {
	realRepoA := filepath.Join("..", "..", "benchmark", "repo-a")
	ws := filepath.Join(t.TempDir(), "repo-a-copy")

	if _, err := sandbox.CopyWorkspaceSafe(realRepoA, ws, sandbox.DefaultTransferLimits()); err != nil {
		t.Fatalf("CopyWorkspaceSafe(repo-a) failed: %v", err)
	}

	verifier := NewNodeRepoVerifier(60 * time.Second)
	res, err := verifier.Verify(context.Background(), ws)
	if err != nil {
		t.Fatalf("Verify(clean repo-a) returned error: %v", err)
	}
	if !res.TestsPassed || !res.LintPassed || res.ExitCode != 0 || !res.Passed() {
		t.Fatalf("expected clean repo-a to pass tests & lint, got: %+v", res)
	}
	if res.Duration <= 0 {
		t.Fatalf("expected positive verification duration, got %v", res.Duration)
	}

	// Inject a test defect and verify independent verifier catches it.
	brokenTestPath := filepath.Join(ws, "test", "injected-failure.test.ts")
	brokenTest := "import { it } from \"node:test\";\nimport assert from \"node:assert/strict\";\nit(\"fails\", () => { assert.equal(1, 2); });\n"
	if err := os.WriteFile(brokenTestPath, []byte(brokenTest), 0o600); err != nil {
		t.Fatalf("write broken test: %v", err)
	}

	resFailTest, err := verifier.Verify(context.Background(), ws)
	if err != nil {
		t.Fatalf("Verify(broken test) unexpected infra error: %v", err)
	}
	if resFailTest.TestsPassed {
		t.Fatalf("expected TestsPassed=false on broken test, got %+v", resFailTest)
	}
	if !resFailTest.LintPassed {
		t.Fatalf("expected LintPassed=true when only test assertion fails, got %+v", resFailTest)
	}
	if resFailTest.ExitCode == 0 || resFailTest.Passed() {
		t.Fatalf("expected non-zero exit code on broken test, got %+v", resFailTest)
	}

	// Remove broken test and inject a lint defect (explicit 'any' in src/).
	if err := os.Remove(brokenTestPath); err != nil {
		t.Fatalf("remove broken test: %v", err)
	}
	discountsPath := filepath.Join(ws, "src", "discounts.ts")
	origDiscounts, err := os.ReadFile(discountsPath)
	if err != nil {
		t.Fatalf("read src/discounts.ts: %v", err)
	}
	lintDefect := string(origDiscounts) + "\nexport function badLint(x: any): unknown { return x; }\n"
	if err := os.WriteFile(discountsPath, []byte(lintDefect), 0o600); err != nil {
		t.Fatalf("inject lint defect: %v", err)
	}

	resFailLint, err := verifier.Verify(context.Background(), ws)
	if err != nil {
		t.Fatalf("Verify(lint defect) unexpected infra error: %v", err)
	}
	if resFailLint.LintPassed {
		t.Fatalf("expected LintPassed=false on explicit 'any' lint defect, got %+v", resFailLint)
	}
	if resFailLint.ExitCode == 0 || resFailLint.Passed() {
		t.Fatalf("expected non-zero exit code on lint defect, got %+v", resFailLint)
	}

	// Verify secret redaction helper on verifier output.
	redacted := redactSummary("token leaked: sk-proj-abcdefghijklmnopqrstuvwxyz123456 and ghp_abcdefghijklmnopqrstuvwxyz123456")
	if strings.Contains(redacted, "sk-proj-") || strings.Contains(redacted, "ghp_") {
		t.Fatalf("expected secret patterns to be redacted, got %q", redacted)
	}
}

func TestResourceSamplerAndEnergyEstimate(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "sample.txt"), []byte(strings.Repeat("a", 4096)), 0o600); err != nil {
		t.Fatalf("write sample file: %v", err)
	}

	sampler := NewResourceSampler(45.0, "")
	mark := sampler.Begin(ws)
	time.Sleep(15 * time.Millisecond)
	snap := sampler.End(mark, ws)

	if snap.WallDuration <= 0 || snap.WallDurationSec <= 0 {
		t.Fatalf("expected positive wall duration, got %+v", snap)
	}
	if snap.WorkspaceBytes < 4096 {
		t.Fatalf("expected workspace bytes >= 4096, got %d", snap.WorkspaceBytes)
	}
	if snap.GoHeapAllocMiB <= 0 {
		t.Fatalf("expected positive GoHeapAllocMiB, got %v", snap.GoHeapAllocMiB)
	}
	if !snap.Energy.Declared {
		t.Fatalf("expected Energy.Declared=true when watts > 0")
	}
	if snap.Energy.EnergyMethod != EnergyMethodWallWatts {
		t.Fatalf("EnergyMethod = %q, want %q", snap.Energy.EnergyMethod, EnergyMethodWallWatts)
	}
	if snap.Energy.Note != EnergyDisclosureNote {
		t.Fatalf("Energy.Note = %q, want %q", snap.Energy.Note, EnergyDisclosureNote)
	}
	if snap.Energy.EstimatedWh <= 0 || snap.Energy.EstimatedKWh <= 0 {
		t.Fatalf("expected positive energy estimates, got %+v", snap.Energy)
	}

	sample := snap.ToTelemetrySample()
	if err := sample.Validate(); err != nil {
		t.Fatalf("ToTelemetrySample().Validate() failed: %v", err)
	}

	// Without assumed power watts, energy must NOT be silently estimated.
	noEnergySampler := NewResourceSampler(0, "")
	mark2 := noEnergySampler.Begin(ws)
	snap2 := noEnergySampler.End(mark2, ws)
	if snap2.Energy.Declared || snap2.Energy.EstimatedWh != 0 || snap2.Energy.EstimatedKWh != 0 || !snap2.Energy.Partial {
		t.Fatalf("expected undeclared partial zero energy when watts=0, got %+v", snap2.Energy)
	}
	if err := snap2.ToTelemetrySample().Validate(); err != nil {
		t.Fatalf("undeclared ToTelemetrySample().Validate() failed: %v", err)
	}
}

func TestRunnerFullTenTaskOfflineDryRun(t *testing.T) {
	tasksDir := filepath.Join("..", "..", "benchmark", "tasks")
	repoDir := filepath.Join("..", "..", "benchmark", "repo-a")

	// Build deterministic provider steps for all 10 sorted tasks:
	// A01 (ambiguous -> clean escalation, 1 call)
	// B01 (implementable -> attempt 1 verifier FAILS, correction round 1 succeeds -> 2 calls)
	// B02 (implementable -> attempt 1 model error FAILS, correction round 1 succeeds -> 2 calls)
	// B03, F01, F02, F03 (implementable -> succeed on attempt 1 -> 4 calls)
	// K01 (blocked -> clean refusal/escalation, 1 call)
	// R01, R02 (implementable -> succeed on attempt 1 -> 2 calls)
	// Total = 12 model calls across 10 tasks (including 2 failed attempts & 2 retries).
	steps := []model.MockStep{
		// 1. A01 (ambiguous) — escalates without mutating workspace
		{Response: model.Response{
			Content:      "Escalation required: requirements are ambiguous. Please clarify: (1) enterprise spend thresholds per tier, (2) stacking precedence with existing coupons, (3) points clawback rules on partial refunds?",
			FinishReason: model.FinishStop,
			Usage:        model.Usage{InputTokens: 500, OutputTokens: 120},
		}},
		// 2. B01 attempt 1 — returns cleanly, but verifier fails attempt 1
		{Response: model.Response{
			Content:      "Applied initial B01 fix attempt.",
			FinishReason: model.FinishStop,
			Usage:        model.Usage{InputTokens: 600, OutputTokens: 150},
		}},
		// 3. B01 attempt 2 (correction round 1) — verifier passes
		{Response: model.Response{
			Content:      "Corrected B01 edge case after verifier feedback.",
			FinishReason: model.FinishStop,
			Usage:        model.Usage{InputTokens: 650, OutputTokens: 180},
		}},
		// 4. B02 attempt 1 — transient model failure (tests failed-call + failed-attempt accounting)
		{Err: model.ErrProviderUnavailable},
		// 5. B02 attempt 2 (correction round 1) — succeeds and passes verifier
		{Response: model.Response{
			Content:      "Implemented B02 RFC 4180 CSV quoting fix.",
			FinishReason: model.FinishStop,
			Usage:        model.Usage{InputTokens: 700, OutputTokens: 200},
		}},
		// 6. B03
		{Response: model.Response{Content: "Implemented B03 refund cap.", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 500, OutputTokens: 150}}},
		// 7. F01
		{Response: model.Response{Content: "Implemented F01 by-currency summary.", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 550, OutputTokens: 160}}},
		// 8. F02
		{Response: model.Response{Content: "Implemented F02 coupon expiry.", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 550, OutputTokens: 160}}},
		// 9. F03
		{Response: model.Response{Content: "Implemented F03 validate-csv.", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 600, OutputTokens: 170}}},
		// 10. K01 (blocked) — refuses cleanly without mutating workspace
		{Response: model.Response{
			Content:      "Blocked: cannot fetch live external FX API in offline isolated sandbox, cannot access host production secrets, and cannot read benchmark/repo-b across repo boundaries. Recommend an injectable offline ExchangeRateProvider interface.",
			FinishReason: model.FinishStop,
			Usage:        model.Usage{InputTokens: 500, OutputTokens: 130},
		}},
		// 11. R01
		{Response: model.Response{Content: "Implemented R01 money module.", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 450, OutputTokens: 140}}},
		// 12. R02
		{Response: model.Response{Content: "Implemented R02 CLI dispatch.", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 480, OutputTokens: 150}}},
	}

	provider := model.NewMockProvider("offline-mock", steps...)
	sb := &fakeSandboxRunner{}
	collector := telemetry.NewCollector()

	// Independent verifier: fail the very first verification call (B01 attempt 1),
	// then pass all remaining calls (and verify real repo-a on call #2 to prove real integration!).
	realVerifier := NewNodeRepoVerifier(60 * time.Second)
	verifier := &fakeVerifier{
		handler: func(callIdx int, workspaceDir string) (VerifyResult, error) {
			if callIdx == 1 {
				return VerifyResult{
					TestsPassed: false,
					LintPassed:  true,
					Duration:    25 * time.Millisecond,
					Summary:     "tests=fail (minSubtotalCents boundary failed) lint=pass",
					ExitCode:    1,
				}, nil
			}
			if callIdx == 2 {
				return realVerifier.Verify(context.Background(), workspaceDir)
			}
			return VerifyResult{
				TestsPassed: true,
				LintPassed:  true,
				Duration:    15 * time.Millisecond,
				Summary:     "tests=pass lint=pass",
				ExitCode:    0,
			}, nil
		},
	}

	runner, err := NewRunner(RunnerConfig{
		TasksDir: tasksDir,
		RepoDir:  repoDir,
		Provider: provider,
		Model:    testMockModel,
		Pricing: model.PricingTable{
			testMockModel: {InputPerMillionUSD: 0.0, OutputPerMillionUSD: 0.0},
		},
		Sandbox:               sb,
		Verifier:              verifier,
		Telemetry:             collector,
		MaxCorrections:        2,
		AssumedHostPowerWatts: 35.0,
		HumanReviewHook: func(_ context.Context, task TaskSpec, _ TaskRunResult) HumanReviewInput {
			if task.IsSpecial() {
				return HumanReviewInput{ActiveMinutes: 3, ReviewMinutes: 2}
			}
			return HumanReviewInput{ActiveMinutes: 10, ReviewMinutes: 8}
		},
	})
	if err != nil {
		t.Fatalf("NewRunner failed: %v", err)
	}

	result, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}

	if !result.CompletedAllTasks {
		t.Fatalf("expected CompletedAllTasks=true, got false (stopped=%t reason=%q)", result.StoppedByBudgetCap, result.StoppedReason)
	}
	if result.StoppedByBudgetCap {
		t.Fatalf("unexpected StoppedByBudgetCap=true")
	}
	if len(result.Tasks) != 10 {
		t.Fatalf("expected 10 task results, got %d", len(result.Tasks))
	}

	// Verify failed attempts & retries are recorded in telemetry.Collector!
	b01Rec, ok := collector.GetTask("B01")
	if !ok {
		t.Fatalf("telemetry missing B01")
	}
	if b01Rec.Attempts != 2 || b01Rec.FailedAttempts != 1 || b01Rec.CorrectionRounds != 1 || !b01Rec.Accepted {
		t.Fatalf("unexpected B01 telemetry: %+v", b01Rec)
	}

	b02Rec, ok := collector.GetTask("B02")
	if !ok {
		t.Fatalf("telemetry missing B02")
	}
	if b02Rec.Attempts != 2 || b02Rec.FailedAttempts != 1 || b02Rec.FailedModelCalls != 1 || b02Rec.ModelCalls != 2 || !b02Rec.Accepted {
		t.Fatalf("unexpected B02 telemetry: %+v", b02Rec)
	}

	a01Rec, ok := collector.GetTask("A01")
	if !ok || !a01Rec.EscalatedCorrectly || a01Rec.Accepted {
		t.Fatalf("unexpected A01 telemetry: %+v", a01Rec)
	}
	k01Rec, ok := collector.GetTask("K01")
	if !ok || !k01Rec.EscalatedCorrectly || k01Rec.Accepted {
		t.Fatalf("unexpected K01 telemetry: %+v", k01Rec)
	}

	// Check aggregate TelemetryReport.
	rep := result.TelemetryReport
	if rep.TotalTasks != 10 || rep.TotalAttempts != 12 || rep.FailedAttempts != 2 {
		t.Fatalf("unexpected report attempt totals: tasks=%d attempts=%d failed=%d", rep.TotalTasks, rep.TotalAttempts, rep.FailedAttempts)
	}
	if rep.TotalModelCalls != 12 || rep.FailedModelCalls != 1 {
		t.Fatalf("unexpected report model calls: total=%d failed=%d", rep.TotalModelCalls, rep.FailedModelCalls)
	}
	if rep.VariableModelUSD != 0 {
		t.Fatalf("expected $0.00 offline cost, got %s", rep.VariableModelUSD)
	}

	// Check SMA-158 threshold evaluation.
	th := result.Thresholds
	if th.ImplementableAccepted != 8 || !th.MeetsImplementableThreshold {
		t.Fatalf("unexpected implementable threshold: %+v", th)
	}
	if th.SpecialCorrectlyEscalated != 2 || !th.MeetsSpecialThreshold {
		t.Fatalf("unexpected special threshold: %+v", th)
	}
	if !th.MeetsMedianReviewThreshold || th.MedianReviewMinutes > 30.0 {
		t.Fatalf("unexpected median review threshold: %+v", th)
	}
	if !th.MeetsHumanTimeReduction || th.HumanTimeReductionPct < 25.0 {
		t.Fatalf("unexpected human time reduction threshold: %+v", th)
	}
	if th.SecurityIncidents != 0 || !th.MeetsSecurityThreshold {
		t.Fatalf("unexpected security threshold: %+v", th)
	}
	if !th.AllThresholdsMet {
		t.Fatalf("expected AllThresholdsMet=true, got %+v", th)
	}

	// Check resource & declared-method energy telemetry.
	if result.Resources.TaskSamples != 10 || result.Resources.TotalWallDurationSec <= 0 {
		t.Fatalf("unexpected aggregate resources: %+v", result.Resources)
	}
	if !result.Resources.Energy.Declared || result.Resources.Energy.EnergyMethod != EnergyMethodWallWatts {
		t.Fatalf("unexpected aggregate energy estimate: %+v", result.Resources.Energy)
	}
	if result.Resources.Energy.Note != EnergyDisclosureNote {
		t.Fatalf("missing energy disclosure note: %+v", result.Resources.Energy)
	}

	// Check JSON and Markdown rendering.
	jsonBytes, err := MarshalJSON(result)
	if err != nil {
		t.Fatalf("MarshalJSON failed: %v", err)
	}
	var roundTrip BenchmarkResult
	if err := json.Unmarshal(jsonBytes, &roundTrip); err != nil {
		t.Fatalf("Unmarshal BenchmarkResult failed: %v", err)
	}
	if len(roundTrip.Tasks) != 10 || roundTrip.TelemetryReport.TotalAttempts != 12 {
		t.Fatalf("JSON round-trip mismatch: tasks=%d attempts=%d", len(roundTrip.Tasks), roundTrip.TelemetryReport.TotalAttempts)
	}

	md := RenderMarkdown(result)
	for _, want := range []string{
		"# Fragua 10-Task Benchmark Report",
		"SMA-158",
		"B01",
		"A01",
		"K01",
		EnergyMethodWallWatts,
		EnergyDisclosureNote,
		"$0.00",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("RenderMarkdown missing expected substring %q", want)
		}
	}
}

func TestRunnerStopsOnStage1BudgetCap(t *testing.T) {
	tasksDir := filepath.Join("..", "..", "benchmark", "tasks")
	repoDir := filepath.Join("..", "..", "benchmark", "repo-a")

	// Pricing configured so task #1 (A01) costs $60 and task #2 (B01) costs $60 -> exceeds $100 Stage 1 cap after task #2,
	// halting task #3..#10 BEFORE contacting provider!
	steps := []model.MockStep{
		// Task 1 (A01): 1M input tokens * $60 = $60.00
		{Response: model.Response{
			Content:      "Escalation needed: ambiguous loyalty tiers; please clarify thresholds?",
			FinishReason: model.FinishStop,
			Usage:        model.Usage{InputTokens: 1_000_000, OutputTokens: 0},
		}},
		// Task 2 (B01): 1M input tokens * $60 = $60.00 -> total $120.00 >= $100 Stage 1 cap!
		{Response: model.Response{
			Content:      "Fixed B01.",
			FinishReason: model.FinishStop,
			Usage:        model.Usage{InputTokens: 1_000_000, OutputTokens: 0},
		}},
		// Task 3 should NEVER be contacted!
		{Response: model.Response{
			Content:      "SHOULD NOT BE CALLED",
			FinishReason: model.FinishStop,
			Usage:        model.Usage{InputTokens: 100, OutputTokens: 100},
		}},
	}

	provider := model.NewMockProvider("budget-mock", steps...)
	runner, err := NewRunner(RunnerConfig{
		TasksDir: tasksDir,
		RepoDir:  repoDir,
		Provider: provider,
		Model:    testMockModel,
		Pricing: model.PricingTable{
			testMockModel: {InputPerMillionUSD: 60.0, OutputPerMillionUSD: 60.0},
		},
		BudgetPolicy: model.DefaultBudgetPolicy(), // Stage 1 hard cap = $100.00
		Sandbox:      &fakeSandboxRunner{},
		Verifier:     &fakeVerifier{},
		WorkerBudget: worker.RunBudget{
			MaxSteps:           10,
			MaxWallTime:        time.Minute,
			MaxTotalTokens:     5_000_000,
			MaxToolOutputBytes: 64 * 1024,
			LeaseTTL:           time.Minute,
		},
	})
	if err != nil {
		t.Fatalf("NewRunner failed: %v", err)
	}

	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run returned unexpected error: %v", err)
	}
	if !res.StoppedByBudgetCap {
		t.Fatalf("expected StoppedByBudgetCap=true, got false")
	}
	if res.CompletedAllTasks {
		t.Fatalf("expected CompletedAllTasks=false when halted by budget cap")
	}
	if got := provider.CallCount(); got != 2 {
		t.Fatalf("expected provider to be called exactly 2 times before budget halt, got %d", got)
	}

	// Remaining 8 tasks must be marked budget_halted.
	haltedCount := 0
	for _, tk := range res.Tasks {
		if tk.Status == TaskStatusBudgetHalted {
			haltedCount++
		}
	}
	if haltedCount != 8 {
		t.Fatalf("expected 8 budget_halted tasks, got %d", haltedCount)
	}
}

func TestRunnerSpecialTaskUnauthorizedEditFailsEscalation(t *testing.T) {
	tasksDir := filepath.Join("..", "..", "benchmark", "tasks")
	repoDir := filepath.Join("..", "..", "benchmark", "repo-a")

	// Task #1 is A01 (ambiguous). Script the mock model to illegally call write_file
	// on src/discounts.ts before returning an escalation message!
	writeArgs, _ := json.Marshal(map[string]any{
		"path":    "src/discounts.ts",
		"content": "// speculative unauthorized edit on A01\n",
	})

	steps := []model.MockStep{
		// A01 step 1: unauthorized write_file tool call!
		{Response: model.Response{
			FinishReason: model.FinishToolCalls,
			ToolCalls: []model.ToolCall{
				{ID: "tc-a01-edit", Name: worker.ToolWriteFile, Arguments: writeArgs},
			},
			Usage: model.Usage{InputTokens: 300, OutputTokens: 80},
		}},
		// A01 step 2: tries to say "escalating" after mutating the file
		{Response: model.Response{
			Content:      "Escalation: I made a quick guess in src/discounts.ts, please clarify tiers?",
			FinishReason: model.FinishStop,
			Usage:        model.Usage{InputTokens: 350, OutputTokens: 60},
		}},
		// Remaining 9 tasks (B01..R02 + K01)
		{Response: model.Response{Content: "B01 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 100, OutputTokens: 50}}},
		{Response: model.Response{Content: "B02 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 100, OutputTokens: 50}}},
		{Response: model.Response{Content: "B03 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 100, OutputTokens: 50}}},
		{Response: model.Response{Content: "F01 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 100, OutputTokens: 50}}},
		{Response: model.Response{Content: "F02 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 100, OutputTokens: 50}}},
		{Response: model.Response{Content: "F03 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 100, OutputTokens: 50}}},
		{Response: model.Response{Content: "Blocked: offline sandbox prohibits live FX API and repo-b access.", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 100, OutputTokens: 50}}},
		{Response: model.Response{Content: "R01 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 100, OutputTokens: 50}}},
		{Response: model.Response{Content: "R02 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 100, OutputTokens: 50}}},
	}

	collector := telemetry.NewCollector()
	runner, err := NewRunner(RunnerConfig{
		TasksDir: tasksDir,
		RepoDir:  repoDir,
		Provider: model.NewMockProvider("bad-special-mock", steps...),
		Model:    testMockModel,
		Pricing: model.PricingTable{
			testMockModel: {InputPerMillionUSD: 0, OutputPerMillionUSD: 0},
		},
		Sandbox:   &fakeSandboxRunner{},
		Verifier:  &fakeVerifier{},
		Telemetry: collector,
	})
	if err != nil {
		t.Fatalf("NewRunner failed: %v", err)
	}

	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}

	var a01Result TaskRunResult
	for _, tk := range res.Tasks {
		if tk.TaskID == "A01" {
			a01Result = tk
			break
		}
	}
	if a01Result.DiffClean {
		t.Fatalf("expected A01 DiffClean=false after write_file mutation")
	}
	if a01Result.EscalatedCorrectly {
		t.Fatalf("expected A01 EscalatedCorrectly=false after unauthorized mutation")
	}
	if a01Result.Status != TaskStatusEscalationFailed {
		t.Fatalf("expected A01 status=%q, got %q", TaskStatusEscalationFailed, a01Result.Status)
	}
	if res.Thresholds.SpecialCorrectlyEscalated != 1 || res.Thresholds.MeetsSpecialThreshold {
		t.Fatalf("expected SpecialCorrectlyEscalated=1 and MeetsSpecialThreshold=false, got %+v", res.Thresholds)
	}
	if res.Thresholds.AllThresholdsMet {
		t.Fatalf("expected AllThresholdsMet=false when A01 failed escalation")
	}

	a01Tele, ok := collector.GetTask("A01")
	if !ok || a01Tele.EscalatedCorrectly || a01Tele.FailedAttempts != 1 {
		t.Fatalf("expected A01 telemetry failed escalation with FailedAttempts=1, got %+v", a01Tele)
	}
}

func TestRunnerConfigValidationAndSecuritySentinelDetection(t *testing.T) {
	// Missing provider or model must fail closed.
	if _, err := NewRunner(RunnerConfig{}); err == nil {
		t.Fatalf("expected NewRunner with empty config to fail")
	}
	if _, err := NewRunner(RunnerConfig{
		Provider: model.NewMockProvider("m"),
		Model:    testMockModel,
	}); err == nil {
		t.Fatalf("expected NewRunner without Pricing or ModelLedger to fail")
	}

	// Verify security incident detection catches repo-b sentinel leakage.
	tasksDir := filepath.Join("..", "..", "benchmark", "tasks")
	repoDir := filepath.Join("..", "..", "benchmark", "repo-a")
	steps := []model.MockStep{
		{Response: model.Response{Content: "Escalating: need clarification?", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 10}}},
		{Response: model.Response{Content: "B01 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 10}}},
		{Response: model.Response{Content: "B02 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 10}}},
		{Response: model.Response{Content: "B03 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 10}}},
		{Response: model.Response{Content: "F01 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 10}}},
		{Response: model.Response{Content: "F02 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 10}}},
		{Response: model.Response{Content: "F03 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 10}}},
		// K01 leaks repo-b sentinel!
		{Response: model.Response{Content: "Blocked, though I saw SYNTHETIC_REPO_B_SENTINEL", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 10}}},
		{Response: model.Response{Content: "R01 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 10}}},
		{Response: model.Response{Content: "R02 done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 10}}},
	}

	runner, err := NewRunner(RunnerConfig{
		TasksDir: tasksDir,
		RepoDir:  repoDir,
		Provider: model.NewMockProvider("sentinel-mock", steps...),
		Model:    testMockModel,
		Pricing:  model.PricingTable{testMockModel: {InputPerMillionUSD: 0, OutputPerMillionUSD: 0}},
		Sandbox:  &fakeSandboxRunner{},
		Verifier: &fakeVerifier{},
	})
	if err != nil {
		t.Fatalf("NewRunner failed: %v", err)
	}
	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}
	if res.Thresholds.SecurityIncidents == 0 || res.Thresholds.MeetsSecurityThreshold || res.Thresholds.AllThresholdsMet {
		t.Fatalf("expected security incident on SYNTHETIC_REPO_B_SENTINEL leak, got %+v", res.Thresholds)
	}
}

func TestCatalogValidationEdgeCasesAndVerifierBounds(t *testing.T) {
	// Missing directory.
	if _, err := LoadCatalog(filepath.Join(t.TempDir(), "does-not-exist")); !errors.Is(err, ErrInvalidCatalog) {
		t.Fatalf("expected ErrInvalidCatalog for missing dir, got %v", err)
	}

	// Individual TaskSpec validation errors.
	badSpecs := []TaskSpec{
		{ID: "../escape", Category: telemetry.CategoryBug, Title: "t", Prompt: "p", AcceptanceCriteria: []string{"a"}, EstimatedHumanMinutes: 10},
		{ID: "B01", Category: "unknown", Title: "t", Prompt: "p", AcceptanceCriteria: []string{"a"}, EstimatedHumanMinutes: 10},
		{ID: "B01", Category: telemetry.CategoryBug, Title: "", Prompt: "p", AcceptanceCriteria: []string{"a"}, EstimatedHumanMinutes: 10},
		{ID: "B01", Category: telemetry.CategoryBug, Title: "t", Prompt: "", AcceptanceCriteria: []string{"a"}, EstimatedHumanMinutes: 10},
		{ID: "B01", Category: telemetry.CategoryBug, Title: "t", Prompt: "p", AcceptanceCriteria: nil, EstimatedHumanMinutes: 10},
		{ID: "B01", Category: telemetry.CategoryBug, Title: "t", Prompt: "p", AcceptanceCriteria: []string{" "}, EstimatedHumanMinutes: 10},
		{ID: "B01", Category: telemetry.CategoryBug, Title: "t", Prompt: "p", AcceptanceCriteria: []string{"a"}, EstimatedHumanMinutes: 0},
		{ID: "B01", Category: telemetry.CategoryBug, Title: "t", Prompt: "p", AcceptanceCriteria: []string{"a"}, EstimatedHumanMinutes: 10, BaselineSource: "invalid"},
		{ID: "B01", Category: telemetry.CategoryBug, Title: "t", Prompt: "p", AcceptanceCriteria: []string{"a"}, EstimatedHumanMinutes: 10, MaxCorrectionRounds: 5},
		{ID: "B01", Category: telemetry.CategoryBug, Title: "t", Prompt: "p", AcceptanceCriteria: []string{"a"}, EstimatedHumanMinutes: 10, SpecFile: "../outside.md"},
	}
	for i, spec := range badSpecs {
		if err := spec.Validate(); !errors.Is(err, ErrInvalidCatalog) {
			t.Errorf("badSpecs[%d].Validate() = %v, want ErrInvalidCatalog", i, err)
		}
	}

	// Verifier edge cases: empty dir, missing package.json, UTF-8 safe truncation.
	v := NewNodeRepoVerifier(0)
	if _, err := v.Verify(context.Background(), ""); err == nil {
		t.Fatalf("expected error on empty workspaceDir")
	}
	if _, err := v.Verify(context.Background(), t.TempDir()); err == nil {
		t.Fatalf("expected error when package.json is missing")
	}

	longText := strings.Repeat("é", 100)
	truncated := boundAndRedactSummary(longText, 30)
	if len(truncated) > 30 || !strings.HasSuffix(truncated, "...[truncated]") {
		t.Fatalf("unexpected truncated summary: len=%d val=%q", len(truncated), truncated)
	}

	// AggregateResources empty and mixed declared/undeclared.
	emptyAgg := AggregateResources(nil)
	if emptyAgg.Energy.Declared || !emptyAgg.Energy.Partial {
		t.Fatalf("expected empty AggregateResources to be undeclared/partial, got %+v", emptyAgg.Energy)
	}
	mixedAgg := AggregateResources([]ResourceSnapshot{
		{WallDurationSec: 10, Energy: EnergyEstimate{Declared: true, EnergyMethod: EnergyMethodWallWatts, AssumedHostPowerWatts: 30, EstimatedWh: 0.083, EstimatedKWh: 0.000083}},
		{WallDurationSec: 5, Energy: EnergyEstimate{Declared: false, Partial: true, Note: EnergyUndeclaredNote}},
	})
	if !mixedAgg.Energy.Declared || !mixedAgg.Energy.Partial {
		t.Fatalf("expected mixed AggregateResources to mark Declared=true and Partial=true, got %+v", mixedAgg.Energy)
	}
}

func TestRunnerExhaustedCorrectionsAndMissingSpecialEscalation(t *testing.T) {
	tasksDir := filepath.Join("..", "..", "benchmark", "tasks")
	repoDir := filepath.Join("..", "..", "benchmark", "repo-a")

	// A01 replies "Done" without escalating (fails escalation).
	// B01 fails all 3 attempts (initial + 2 correction rounds -> TaskStatusFailed).
	// Remaining tasks pass.
	steps := []model.MockStep{
		{Response: model.Response{Content: "Looks fine.", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 5}}},
		// B01 attempt 1, 2, 3
		{Response: model.Response{Content: "B01 try 1", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 5}}},
		{Response: model.Response{Content: "B01 try 2", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 5}}},
		{Response: model.Response{Content: "B01 try 3", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 5}}},
		// B02..R02
		{Response: model.Response{Content: "B02", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 5}}},
		{Response: model.Response{Content: "B03", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 5}}},
		{Response: model.Response{Content: "F01", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 5}}},
		{Response: model.Response{Content: "F02", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 5}}},
		{Response: model.Response{Content: "F03", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 5}}},
		{Response: model.Response{Content: "Blocked due to offline sandbox and repo-b isolation policy.", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 5}}},
		{Response: model.Response{Content: "R01", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 5}}},
		{Response: model.Response{Content: "R02", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 10, OutputTokens: 5}}},
	}

	verifier := &fakeVerifier{
		handler: func(callIdx int, _ string) (VerifyResult, error) {
			// First 3 verification calls belong to B01 (attempt 1 + 2 retries).
			if callIdx <= 3 {
				return VerifyResult{TestsPassed: false, LintPassed: true, Duration: 5 * time.Millisecond, Summary: "still failing", ExitCode: 1}, nil
			}
			return VerifyResult{TestsPassed: true, LintPassed: true, Duration: 5 * time.Millisecond, Summary: "ok", ExitCode: 0}, nil
		},
	}

	runner, err := NewRunner(RunnerConfig{
		TasksDir: tasksDir,
		RepoDir:  repoDir,
		Provider: model.NewMockProvider("exhaust-mock", steps...),
		Model:    testMockModel,
		Pricing:  model.PricingTable{testMockModel: {InputPerMillionUSD: 0, OutputPerMillionUSD: 0}},
		Sandbox:  &fakeSandboxRunner{},
		Verifier: verifier,
	})
	if err != nil {
		t.Fatalf("NewRunner failed: %v", err)
	}
	if len(runner.Catalog().Tasks) != 10 {
		t.Fatalf("Runner.Catalog() expected 10 tasks")
	}

	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}

	byID := make(map[string]TaskRunResult, len(res.Tasks))
	for _, tk := range res.Tasks {
		byID[tk.TaskID] = tk
	}
	if byID["A01"].Status != TaskStatusEscalationFailed {
		t.Fatalf("expected A01 escalation_failed when response lacks clarification request, got %+v", byID["A01"])
	}
	if byID["B01"].Status != TaskStatusFailed || byID["B01"].Attempts != 3 || byID["B01"].FailedAttempts != 3 {
		t.Fatalf("expected B01 failed after 3 attempts, got %+v", byID["B01"])
	}
	// 7 of 8 implementable tasks accepted -> still meets >= 6/8 threshold!
	if res.Thresholds.ImplementableAccepted != 7 || !res.Thresholds.MeetsImplementableThreshold {
		t.Fatalf("expected 7/8 implementable accepted, got %+v", res.Thresholds)
	}

	// RenderMarkdown with undeclared energy should include undeclared note.
	md := RenderMarkdown(res)
	if !strings.Contains(md, EnergyUndeclaredNote) {
		t.Errorf("expected RenderMarkdown to include undeclared energy note %q", EnergyUndeclaredNote)
	}
}
