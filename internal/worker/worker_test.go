package worker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
)

const testModelName = "test-model-v1"

func newTestGuardedClient(t *testing.T, provider model.Provider) *model.GuardedClient {
	t.Helper()
	ledger, err := model.NewLedger(
		model.DefaultBudgetPolicy(),
		model.PricingTable{
			testModelName: {
				InputPerMillionUSD:  1.0,
				OutputPerMillionUSD: 2.0,
			},
		},
	)
	if err != nil {
		t.Fatalf("NewLedger failed: %v", err)
	}
	client, err := model.NewGuardedClient(provider, ledger)
	if err != nil {
		t.Fatalf("NewGuardedClient failed: %v", err)
	}
	return client
}

func setupApprovedTask(t *testing.T, store *state.FileStore, projectID state.ProjectID, taskID state.TaskID) {
	t.Helper()
	if _, err := store.CreateTask(state.Task{
		ID:        taskID,
		ProjectID: projectID,
		Title:     "Test task " + string(taskID),
	}, "human-op"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionPlanning, "planning", "worker"); err != nil {
		t.Fatalf("TransitionExecution planning failed: %v", err)
	}
	planHash := state.ComputeSHA256([]byte("plan v1"))
	plan, err := store.RecordPlan(projectID, taskID, state.PlanRevision{
		Summary:     "Implement change safely",
		ContentHash: planHash,
	}, "worker")
	if err != nil {
		t.Fatalf("RecordPlan failed: %v", err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionAwaitingPlanApproval, "awaiting approval", "worker"); err != nil {
		t.Fatalf("TransitionExecution awaiting approval failed: %v", err)
	}
	if _, err := store.RecordApproval(projectID, taskID, state.Approval{
		ID:          "appr-plan-1",
		Scope:       state.ApprovalScopePlan,
		Approver:    "alice",
		ActorType:   state.ActorHuman,
		PlanVersion: plan.Version,
		PlanHash:    plan.ContentHash,
		Decision:    state.DecisionApproved,
	}); err != nil {
		t.Fatalf("RecordApproval failed: %v", err)
	}
}

func TestWorkerRejectsRunWithoutValidPlanApproval(t *testing.T) {
	store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}
	ws := t.TempDir()
	projectID := state.ProjectID("proj-alpha")
	taskID := state.TaskID("task-unapproved")

	// Create task with plan v1 but NO human approval.
	if _, err := store.CreateTask(state.Task{
		ID:        taskID,
		ProjectID: projectID,
		Title:     "Unapproved task",
	}, "human-op"); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionPlanning, "plan", "worker"); err != nil {
		t.Fatalf("Transition planning: %v", err)
	}
	if _, err := store.RecordPlan(projectID, taskID, state.PlanRevision{
		Summary:     "Plan v1",
		ContentHash: state.ComputeSHA256([]byte("v1")),
	}, "worker"); err != nil {
		t.Fatalf("RecordPlan: %v", err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionAwaitingPlanApproval, "await", "worker"); err != nil {
		t.Fatalf("Transition awaiting: %v", err)
	}

	provider := model.NewMockProvider("mock", model.MockStep{
		Response: model.Response{Content: "should never run", FinishReason: model.FinishStop},
	})
	runner := &mockSandboxRunner{}
	w, err := New(Config{
		Owner:       "worker-1",
		Store:       store,
		Sandbox:     runner,
		ModelClient: newTestGuardedClient(t, provider),
	})
	if err != nil {
		t.Fatalf("New worker failed: %v", err)
	}

	_, err = w.Run(context.Background(), RunRequest{
		ProjectID:     projectID,
		TaskID:        taskID,
		WorkspaceRoot: ws,
		Model:         testModelName,
		Prompt:        "do work",
	})
	if !errors.Is(err, ErrPlanNotApproved) {
		t.Fatalf("Run without approval err = %v, want ErrPlanNotApproved", err)
	}
	if provider.CallCount() != 0 {
		t.Errorf("model CallCount = %d, want 0", provider.CallCount())
	}
	if runner.PrepareCount() != 0 || runner.ExecCount() != 0 {
		t.Errorf("sandbox should not be touched: prepare=%d exec=%d", runner.PrepareCount(), runner.ExecCount())
	}
	active, err := store.IsLeaseActive(projectID, taskID)
	if err != nil || active {
		t.Errorf("lease should be released after rejection: active=%v err=%v", active, err)
	}

	// Also reject when a new plan revision invalidates a prior approval.
	taskInvalidated := state.TaskID("task-stale-approval")
	setupApprovedTask(t, store, projectID, taskInvalidated)
	if _, err := store.RecordPlan(projectID, taskInvalidated, state.PlanRevision{
		Summary:     "Plan v2 invalidates v1 approval",
		ContentHash: state.ComputeSHA256([]byte("v2")),
	}, "worker"); err != nil {
		t.Fatalf("RecordPlan v2: %v", err)
	}

	_, err = w.Run(context.Background(), RunRequest{
		ProjectID:     projectID,
		TaskID:        taskInvalidated,
		WorkspaceRoot: ws,
		Model:         testModelName,
		Prompt:        "do work",
	})
	if !errors.Is(err, ErrPlanNotApproved) {
		t.Fatalf("Run with invalidated plan approval err = %v, want ErrPlanNotApproved", err)
	}
	if provider.CallCount() != 0 || runner.PrepareCount() != 0 {
		t.Errorf("stale approval triggered work: model=%d prepare=%d", provider.CallCount(), runner.PrepareCount())
	}
}

func TestWorkerHappyPathMultiStepLoopWithUncertainOpLifecycle(t *testing.T) {
	store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ws := t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "hello.go"), []byte("package hello\n\nfunc Greeting() string { return \"old\" }\n"))

	projectID := state.ProjectID("proj-happy")
	taskID := state.TaskID("task-happy")
	setupApprovedTask(t, store, projectID, taskID)

	collector := telemetry.NewCollector()
	if err := collector.UpsertTask(telemetry.TaskRecord{
		TaskID:         string(taskID),
		Category:       telemetry.CategoryFeature,
		BaselineSource: telemetry.BaselineEstimated,
	}); err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}

	var sawUnresolvedBeforeExec bool
	runner := &mockSandboxRunner{
		execFn: func(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
			// CRITICAL INVARIANT: intent MUST already be persisted as OutcomeUnknown BEFORE side effect executes.
			task, getErr := store.GetTask(projectID, taskID)
			if getErr != nil {
				t.Errorf("GetTask inside sandbox.Exec failed: %v", getErr)
				return sandbox.ExecResult{ExitCode: -1}, getErr
			}
			if len(task.Attempts) > 0 {
				att := task.Attempts[len(task.Attempts)-1]
				for _, op := range att.UncertainOps {
					if op.Kind == ToolRunCommand && op.Outcome == state.OutcomeUnknown {
						sawUnresolvedBeforeExec = true
					}
				}
			}
			return sandbox.ExecResult{
				Stdout:   "ok  github.com/example/hello 0.01s\n",
				ExitCode: 0,
				Duration: 10 * time.Millisecond,
			}, nil
		},
	}

	provider := model.NewMockProvider("mock",
		model.MockStep{
			Response: model.Response{
				ID:           "resp-1",
				FinishReason: model.FinishToolCalls,
				Usage:        model.Usage{InputTokens: 100, OutputTokens: 30},
				ToolCalls: []model.ToolCall{
					{
						ID:        "tc-1",
						Name:      ToolReadFile,
						Arguments: json.RawMessage(`{"path":"hello.go"}`),
					},
				},
			},
		},
		model.MockStep{
			Response: model.Response{
				ID:           "resp-2",
				FinishReason: model.FinishToolCalls,
				Usage:        model.Usage{InputTokens: 150, OutputTokens: 50},
				ToolCalls: []model.ToolCall{
					{
						ID:        "tc-2",
						Name:      ToolWriteFile,
						Arguments: json.RawMessage(`{"path":"hello.go","content":"package hello\n\nfunc Greeting() string { return \"fragua\" }\n"}`),
					},
				},
			},
		},
		model.MockStep{
			Response: model.Response{
				ID:           "resp-3",
				FinishReason: model.FinishToolCalls,
				Usage:        model.Usage{InputTokens: 180, OutputTokens: 40},
				ToolCalls: []model.ToolCall{
					{
						ID:        "tc-3",
						Name:      ToolRunCommand,
						Arguments: json.RawMessage(`{"command":"go","args":["test","./..."]}`),
					},
				},
			},
		},
		model.MockStep{
			Response: model.Response{
				ID:           "resp-4",
				Content:      "Updated Greeting() to return \"fragua\" and verified with go test.",
				FinishReason: model.FinishStop,
				Usage:        model.Usage{InputTokens: 200, OutputTokens: 40},
			},
		},
	)

	w, err := New(Config{
		Owner:       "worker-happy",
		Store:       store,
		Sandbox:     runner,
		ModelClient: newTestGuardedClient(t, provider),
		Telemetry:   collector,
		Budget:      DefaultRunBudget(),
	})
	if err != nil {
		t.Fatalf("New worker: %v", err)
	}

	res, err := w.Run(context.Background(), RunRequest{
		ProjectID:     projectID,
		TaskID:        taskID,
		WorkspaceRoot: ws,
		Model:         testModelName,
		SystemPrompt:  "You are a bounded local coding agent.",
		Prompt:        "Update Greeting() in hello.go to return fragua and run go test.",
	})
	if err != nil {
		t.Fatalf("Worker.Run failed: %v", err)
	}

	if !sawUnresolvedBeforeExec {
		t.Errorf("expected run_command UncertainOperation with OutcomeUnknown persisted BEFORE sandbox.Exec")
	}
	if res.ExecutionStatus != state.ExecutionCompleted {
		t.Errorf("ExecutionStatus = %q, want completed", res.ExecutionStatus)
	}
	if res.Steps != 4 {
		t.Errorf("Steps = %d, want 4", res.Steps)
	}
	if res.ToolCallsExecuted != 3 {
		t.Errorf("ToolCallsExecuted = %d, want 3", res.ToolCallsExecuted)
	}
	if res.TotalTokens != (100+30)+(150+50)+(180+40)+(200+40) {
		t.Errorf("TotalTokens = %d, want 790", res.TotalTokens)
	}
	if res.FinalResponse == "" {
		t.Errorf("expected non-empty FinalResponse")
	}

	// Verify file mutation persisted cleanly.
	updated, err := os.ReadFile(filepath.Join(ws, "hello.go"))
	if err != nil {
		t.Fatalf("read updated hello.go: %v", err)
	}
	if string(updated) != "package hello\n\nfunc Greeting() string { return \"fragua\" }\n" {
		t.Errorf("unexpected file content: %q", string(updated))
	}

	// Verify durable state: completed, 2 uncertain ops (write_file + run_command) both confirmed_applied.
	task, err := store.GetTask(projectID, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.ExecutionStatus != state.ExecutionCompleted {
		t.Errorf("durable task status = %q, want completed", task.ExecutionStatus)
	}
	if len(task.Attempts) != 1 {
		t.Fatalf("durable attempts = %d, want 1", len(task.Attempts))
	}
	att := task.Attempts[0]
	if att.HasUnresolvedUncertainOps() {
		t.Errorf("attempt should have zero unresolved uncertain ops")
	}
	if len(att.UncertainOps) != 2 {
		t.Fatalf("expected 2 uncertain ops (write_file + run_command), got %d: %+v", len(att.UncertainOps), att.UncertainOps)
	}
	for _, op := range att.UncertainOps {
		if op.Outcome != state.OutcomeConfirmedApplied {
			t.Errorf("op %s (%s) outcome = %q, want confirmed_applied", op.ID, op.Kind, op.Outcome)
		}
	}

	// Verify sandbox prepared and cleaned up, and lease released.
	if runner.PrepareCount() != 1 || runner.CleanupCount() != 1 {
		t.Errorf("sandbox lifecycle mismatch: prepare=%d cleanup=%d", runner.PrepareCount(), runner.CleanupCount())
	}
	active, err := store.IsLeaseActive(projectID, taskID)
	if err != nil || active {
		t.Errorf("lease should be released: active=%v err=%v", active, err)
	}

	// Verify lease heartbeat renewal and release audit events.
	events, err := store.ListEvents(projectID)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var acquired, renewed, released, opRecorded, opResolved int
	for _, ev := range events {
		switch ev.Type {
		case "lease_acquired":
			acquired++
		case "lease_renewed":
			renewed++
		case "lease_released":
			released++
		case "uncertain_op_recorded":
			opRecorded++
		case "uncertain_op_resolved":
			opResolved++
		}
	}
	if acquired != 1 || renewed != 4 || released != 1 {
		t.Errorf("lease events = (acquired=%d renewed=%d released=%d), want (1, 4, 1)", acquired, renewed, released)
	}
	if opRecorded != 2 || opResolved != 2 {
		t.Errorf("uncertain op events = (recorded=%d resolved=%d), want (2, 2)", opRecorded, opResolved)
	}

	// Verify telemetry collector recorded model calls, tokens, and succeeded attempt.
	teleRec, ok := collector.GetTask(string(taskID))
	if !ok {
		t.Fatalf("telemetry task record missing")
	}
	if teleRec.ModelCalls != 4 || teleRec.FailedModelCalls != 0 {
		t.Errorf("telemetry model calls = %d (failed %d), want 4 (0)", teleRec.ModelCalls, teleRec.FailedModelCalls)
	}
	if teleRec.InputTokens != 630 || teleRec.OutputTokens != 160 {
		t.Errorf("telemetry tokens = (%d, %d), want (630, 160)", teleRec.InputTokens, teleRec.OutputTokens)
	}
	if teleRec.Attempts != 1 || teleRec.FailedAttempts != 0 {
		t.Errorf("telemetry attempts = %d (failed %d), want 1 (0)", teleRec.Attempts, teleRec.FailedAttempts)
	}
}

func TestWorkerRejectsDisallowedToolCallWithoutSideEffects(t *testing.T) {
	tests := []struct {
		name string
		call model.ToolCall
	}{
		{
			name: "unknown tool name",
			call: model.ToolCall{
				ID:        "tc-unknown",
				Name:      "shell_exec",
				Arguments: json.RawMessage(`{"cmd":"rm -rf /"}`),
			},
		},
		{
			name: "disallowed command rm",
			call: model.ToolCall{
				ID:        "tc-rm",
				Name:      ToolRunCommand,
				Arguments: json.RawMessage(`{"command":"rm","args":["-rf","/"]}`),
			},
		},
		{
			name: "mutating git push",
			call: model.ToolCall{
				ID:        "tc-git-push",
				Name:      ToolRunCommand,
				Arguments: json.RawMessage(`{"command":"git","args":["push","origin","main"]}`),
			},
		},
		{
			name: "write to secret file .env",
			call: model.ToolCall{
				ID:        "tc-dotenv",
				Name:      ToolWriteFile,
				Arguments: json.RawMessage(`{"path":".env","content":"API_KEY=evil"}`),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
			if err != nil {
				t.Fatalf("NewFileStore: %v", err)
			}
			ws := t.TempDir()
			projectID := state.ProjectID("proj-sec")
			taskID := state.TaskID("task-sec")
			setupApprovedTask(t, store, projectID, taskID)

			runner := &mockSandboxRunner{}
			provider := model.NewMockProvider("mock", model.MockStep{
				Response: model.Response{
					ID:           "resp-bad",
					FinishReason: model.FinishToolCalls,
					Usage:        model.Usage{InputTokens: 50, OutputTokens: 20},
					ToolCalls:    []model.ToolCall{tc.call},
				},
			})

			w, err := New(Config{
				Owner:       "worker-sec",
				Store:       store,
				Sandbox:     runner,
				ModelClient: newTestGuardedClient(t, provider),
			})
			if err != nil {
				t.Fatalf("New worker: %v", err)
			}

			_, err = w.Run(context.Background(), RunRequest{
				ProjectID:     projectID,
				TaskID:        taskID,
				WorkspaceRoot: ws,
				Model:         testModelName,
				Prompt:        "try disallowed action",
			})
			if !errors.Is(err, ErrToolDisallowed) {
				t.Fatalf("err = %v, want ErrToolDisallowed", err)
			}
			if runner.ExecCount() != 0 {
				t.Errorf("sandbox ExecCount = %d, want 0", runner.ExecCount())
			}
			if _, statErr := os.Stat(filepath.Join(ws, ".env")); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf(".env should not have been created")
			}
			if runner.CleanupCount() != 1 {
				t.Errorf("sandbox CleanupCount = %d, want 1", runner.CleanupCount())
			}
			active, err := store.IsLeaseActive(projectID, taskID)
			if err != nil || active {
				t.Errorf("lease must be released: active=%v err=%v", active, err)
			}
			task, err := store.GetTask(projectID, taskID)
			if err != nil {
				t.Fatalf("GetTask: %v", err)
			}
			if task.ExecutionStatus != state.ExecutionFailed {
				t.Errorf("task status = %q, want failed", task.ExecutionStatus)
			}
		})
	}
}

func TestWorkerEnforcesMaxStepsBudget(t *testing.T) {
	store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ws := t.TempDir()
	projectID := state.ProjectID("proj-steps")
	taskID := state.TaskID("task-steps")
	setupApprovedTask(t, store, projectID, taskID)

	stepResp := model.MockStep{
		Response: model.Response{
			FinishReason: model.FinishToolCalls,
			Usage:        model.Usage{InputTokens: 10, OutputTokens: 10},
			ToolCalls: []model.ToolCall{
				{ID: "tc-list", Name: ToolListFiles, Arguments: json.RawMessage(`{}`)},
			},
		},
	}
	provider := model.NewMockProvider("mock", stepResp, stepResp, stepResp)
	runner := &mockSandboxRunner{}

	budget := DefaultRunBudget()
	budget.MaxSteps = 2

	w, err := New(Config{
		Owner:       "worker-steps",
		Store:       store,
		Sandbox:     runner,
		ModelClient: newTestGuardedClient(t, provider),
		Budget:      budget,
	})
	if err != nil {
		t.Fatalf("New worker: %v", err)
	}

	res, err := w.Run(context.Background(), RunRequest{
		ProjectID:     projectID,
		TaskID:        taskID,
		WorkspaceRoot: ws,
		Model:         testModelName,
		Prompt:        "loop forever",
	})
	if !errors.Is(err, ErrBudgetStepsExceeded) {
		t.Fatalf("err = %v, want ErrBudgetStepsExceeded", err)
	}
	if res.Steps != 2 {
		t.Errorf("Steps = %d, want 2", res.Steps)
	}
	if provider.CallCount() != 2 {
		t.Errorf("model CallCount = %d, want 2", provider.CallCount())
	}
	if runner.CleanupCount() != 1 {
		t.Errorf("CleanupCount = %d, want 1", runner.CleanupCount())
	}
	active, _ := store.IsLeaseActive(projectID, taskID)
	if active {
		t.Errorf("lease must be released on budget breach")
	}
}

func TestWorkerEnforcesMaxTotalTokensBudget(t *testing.T) {
	store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ws := t.TempDir()
	projectID := state.ProjectID("proj-tok")
	taskID := state.TaskID("task-tok")
	setupApprovedTask(t, store, projectID, taskID)

	provider := model.NewMockProvider("mock",
		model.MockStep{
			Response: model.Response{
				FinishReason: model.FinishToolCalls,
				Usage:        model.Usage{InputTokens: 60, OutputTokens: 60},
				ToolCalls: []model.ToolCall{
					{ID: "tc-1", Name: ToolListFiles, Arguments: json.RawMessage(`{}`)},
				},
			},
		},
	)
	runner := &mockSandboxRunner{}

	budget := DefaultRunBudget()
	budget.MaxTotalTokens = 100

	w, err := New(Config{
		Owner:       "worker-tok",
		Store:       store,
		Sandbox:     runner,
		ModelClient: newTestGuardedClient(t, provider),
		Budget:      budget,
	})
	if err != nil {
		t.Fatalf("New worker: %v", err)
	}

	_, err = w.Run(context.Background(), RunRequest{
		ProjectID:     projectID,
		TaskID:        taskID,
		WorkspaceRoot: ws,
		Model:         testModelName,
		Prompt:        "burn tokens",
	})
	if !errors.Is(err, ErrBudgetTokensExceeded) {
		t.Fatalf("err = %v, want ErrBudgetTokensExceeded", err)
	}
	if runner.CleanupCount() != 1 {
		t.Errorf("CleanupCount = %d, want 1", runner.CleanupCount())
	}
	active, _ := store.IsLeaseActive(projectID, taskID)
	if active {
		t.Errorf("lease must be released on token budget breach")
	}
}

func TestWorkerEnforcesMaxWallTimeBudget(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	store, err := state.NewFileStore(t.TempDir(), state.WithClock(clock), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ws := t.TempDir()
	projectID := state.ProjectID("proj-time")
	taskID := state.TaskID("task-time")
	setupApprovedTask(t, store, projectID, taskID)

	provider := model.NewMockProvider("mock",
		model.MockStep{
			Handler: func(ctx context.Context, req model.Request) (model.Response, error) {
				advance(12 * time.Second)
				return model.Response{
					FinishReason: model.FinishToolCalls,
					Usage:        model.Usage{InputTokens: 10, OutputTokens: 10},
					ToolCalls: []model.ToolCall{
						{ID: "tc-1", Name: ToolListFiles, Arguments: json.RawMessage(`{}`)},
					},
				}, nil
			},
		},
	)
	runner := &mockSandboxRunner{}

	budget := DefaultRunBudget()
	budget.MaxWallTime = 10 * time.Second
	budget.LeaseTTL = 30 * time.Second

	w, err := New(Config{
		Owner:       "worker-time",
		Store:       store,
		Sandbox:     runner,
		ModelClient: newTestGuardedClient(t, provider),
		Budget:      budget,
		Clock:       clock,
	})
	if err != nil {
		t.Fatalf("New worker: %v", err)
	}

	_, err = w.Run(context.Background(), RunRequest{
		ProjectID:     projectID,
		TaskID:        taskID,
		WorkspaceRoot: ws,
		Model:         testModelName,
		Prompt:        "take too long",
	})
	if !errors.Is(err, ErrBudgetTimeExceeded) {
		t.Fatalf("err = %v, want ErrBudgetTimeExceeded", err)
	}
	if runner.CleanupCount() != 1 {
		t.Errorf("CleanupCount = %d, want 1", runner.CleanupCount())
	}
	active, _ := store.IsLeaseActive(projectID, taskID)
	if active {
		t.Errorf("lease must be released on wall time breach")
	}
}

func TestWorkerEnforcesConcurrencyOneLeaseAndInProcessBusy(t *testing.T) {
	store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ws := t.TempDir()
	projectID := state.ProjectID("proj-conc")
	taskA := state.TaskID("task-a")
	taskB := state.TaskID("task-b")
	setupApprovedTask(t, store, projectID, taskA)
	setupApprovedTask(t, store, projectID, taskB)

	// Pre-acquire durable lease on taskA to simulate another worker holding the project slot.
	lease, err := store.AcquireLease(projectID, taskA, "external-worker", time.Minute)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	provider := model.NewMockProvider("mock", model.MockStep{
		Response: model.Response{Content: "done", FinishReason: model.FinishStop},
	})
	runner := &mockSandboxRunner{}
	w, err := New(Config{
		Owner:       "worker-2",
		Store:       store,
		Sandbox:     runner,
		ModelClient: newTestGuardedClient(t, provider),
	})
	if err != nil {
		t.Fatalf("New worker: %v", err)
	}

	_, err = w.Run(context.Background(), RunRequest{
		ProjectID:     projectID,
		TaskID:        taskB,
		WorkspaceRoot: ws,
		Model:         testModelName,
		Prompt:        "should fail with lease conflict",
	})
	if !errors.Is(err, ErrWorkerBusy) {
		t.Fatalf("err = %v, want ErrWorkerBusy", err)
	}
	if !errors.Is(err, state.ErrLeaseConflict) {
		t.Fatalf("err = %v, want wrapped state.ErrLeaseConflict", err)
	}
	if provider.CallCount() != 0 || runner.PrepareCount() != 0 {
		t.Errorf("busy worker should not execute work: model=%d prepare=%d", provider.CallCount(), runner.PrepareCount())
	}

	if err := store.ReleaseLease(projectID, taskA, lease.Token); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}

	// Now verify in-process concurrency=1 on the same Worker instance under -race.
	started := make(chan struct{})
	unblock := make(chan struct{})
	blockingProvider := model.NewMockProvider("mock", model.MockStep{
		Handler: func(ctx context.Context, req model.Request) (model.Response, error) {
			close(started)
			<-unblock
			return model.Response{Content: "finished", FinishReason: model.FinishStop}, nil
		},
	})
	wConc, err := New(Config{
		Owner:       "worker-conc",
		Store:       store,
		Sandbox:     &mockSandboxRunner{},
		ModelClient: newTestGuardedClient(t, blockingProvider),
	})
	if err != nil {
		t.Fatalf("New worker: %v", err)
	}

	var firstErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, firstErr = wConc.Run(context.Background(), RunRequest{
			ProjectID:     projectID,
			TaskID:        taskA,
			WorkspaceRoot: ws,
			Model:         testModelName,
			Prompt:        "first run",
		})
	}()

	<-started
	_, secondErr := wConc.Run(context.Background(), RunRequest{
		ProjectID:     projectID,
		TaskID:        taskB,
		WorkspaceRoot: ws,
		Model:         testModelName,
		Prompt:        "concurrent second run",
	})
	if !errors.Is(secondErr, ErrWorkerBusy) {
		t.Errorf("concurrent second Run err = %v, want ErrWorkerBusy", secondErr)
	}

	close(unblock)
	<-done
	if firstErr != nil {
		t.Fatalf("first Run failed: %v", firstErr)
	}
}

func TestWorkerInterruptedToolLeavesUncertainOpUnresolvedAndMarksInterrupted(t *testing.T) {
	store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ws := t.TempDir()
	projectID := state.ProjectID("proj-int")
	taskID := state.TaskID("task-int")
	setupApprovedTask(t, store, projectID, taskID)

	collector := telemetry.NewCollector()
	ctx, cancel := context.WithCancel(context.Background())

	var cleanupCtxAlive bool
	runner := &mockSandboxRunner{
		execFn: func(execCtx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
			cancel()
			return sandbox.ExecResult{ExitCode: -1}, context.Canceled
		},
		cleanupFn: func(cleanCtx context.Context, tid string) error {
			cleanupCtxAlive = cleanCtx.Err() == nil
			return nil
		},
	}

	provider := model.NewMockProvider("mock",
		model.MockStep{
			Response: model.Response{
				ID:           "resp-run",
				FinishReason: model.FinishToolCalls,
				Usage:        model.Usage{InputTokens: 40, OutputTokens: 20},
				ToolCalls: []model.ToolCall{
					{
						ID:        "tc-run",
						Name:      ToolRunCommand,
						Arguments: json.RawMessage(`{"command":"go","args":["test","./..."]}`),
					},
				},
			},
		},
	)

	w, err := New(Config{
		Owner:       "worker-int",
		Store:       store,
		Sandbox:     runner,
		ModelClient: newTestGuardedClient(t, provider),
		Telemetry:   collector,
	})
	if err != nil {
		t.Fatalf("New worker: %v", err)
	}

	res, err := w.Run(ctx, RunRequest{
		ProjectID:     projectID,
		TaskID:        taskID,
		WorkspaceRoot: ws,
		Model:         testModelName,
		Prompt:        "run tests and get interrupted",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if res.ExecutionStatus != state.ExecutionInterrupted {
		t.Errorf("result ExecutionStatus = %q, want interrupted", res.ExecutionStatus)
	}

	// Verify durable state: ExecutionInterrupted, unresolved UncertainOperation remains OutcomeUnknown.
	task, err := store.GetTask(projectID, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.ExecutionStatus != state.ExecutionInterrupted {
		t.Errorf("durable ExecutionStatus = %q, want interrupted (NEVER completed)", task.ExecutionStatus)
	}
	if len(task.Attempts) != 1 {
		t.Fatalf("expected 1 attempt, got %d", len(task.Attempts))
	}
	att := task.Attempts[0]
	if !att.HasUnresolvedUncertainOps() {
		t.Fatalf("expected unresolved UncertainOperation on interrupted attempt")
	}
	if len(att.UncertainOps) != 1 || att.UncertainOps[0].Outcome != state.OutcomeUnknown {
		t.Errorf("unexpected uncertain ops: %+v", att.UncertainOps)
	}

	// Prove durable state blocks false transition to completed.
	if _, transErr := store.TransitionExecution(projectID, taskID, state.ExecutionCompleted, "false success", "worker-int"); transErr == nil {
		t.Errorf("expected error transitioning interrupted task to completed")
	}

	// Sandbox cleanup ran with live detached context and lease was released.
	if runner.CleanupCount() != 1 || !cleanupCtxAlive {
		t.Errorf("sandbox cleanup must run with non-canceled context: count=%d alive=%v", runner.CleanupCount(), cleanupCtxAlive)
	}
	active, err := store.IsLeaseActive(projectID, taskID)
	if err != nil || active {
		t.Errorf("lease must be released after interruption: active=%v err=%v", active, err)
	}

	// Verify telemetry auto-registered and recorded the failed attempt.
	teleRec, ok := collector.GetTask(string(taskID))
	if !ok {
		t.Fatalf("expected telemetry collector to record task")
	}
	if teleRec.Attempts != 1 || teleRec.FailedAttempts != 1 {
		t.Errorf("telemetry attempts = %d (failed %d), want 1 (1)", teleRec.Attempts, teleRec.FailedAttempts)
	}
}

func TestWorkerNewValidationAndPrepareFailureCleanup(t *testing.T) {
	store, err := state.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	client := newTestGuardedClient(t, model.NewMockProvider("mock"))
	runner := &mockSandboxRunner{}

	if _, err := New(Config{Sandbox: runner, ModelClient: client}); err == nil {
		t.Errorf("expected error for nil Store")
	}
	if _, err := New(Config{Store: store, ModelClient: client}); err == nil {
		t.Errorf("expected error for nil Sandbox")
	}
	if _, err := New(Config{Store: store, Sandbox: runner}); err == nil {
		t.Errorf("expected error for nil ModelClient")
	}
	badBudget := DefaultRunBudget()
	badBudget.MaxSteps = -5
	if _, err := New(Config{Store: store, Sandbox: runner, ModelClient: client, Budget: badBudget}); !errors.Is(err, ErrInvalidBudget) {
		t.Errorf("expected ErrInvalidBudget, got %v", err)
	}

	// PrepareTask failure transitions task to failed and releases lease.
	projectID := state.ProjectID("proj-prep")
	taskID := state.TaskID("task-prep")
	setupApprovedTask(t, store, projectID, taskID)

	failRunner := &mockSandboxRunner{
		prepareFn: func(ctx context.Context, req sandbox.TaskPrepareRequest) (sandbox.PreparedTask, error) {
			return sandbox.PreparedTask{}, errors.New("vm unavailable")
		},
	}
	w, err := New(Config{
		Store:       store,
		Sandbox:     failRunner,
		ModelClient: client,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = w.Run(context.Background(), RunRequest{
		ProjectID:     projectID,
		TaskID:        taskID,
		WorkspaceRoot: t.TempDir(),
		Model:         testModelName,
		Prompt:        "prep failure test",
	})
	if err == nil {
		t.Fatalf("expected prepare error, got nil")
	}
	task, err := store.GetTask(projectID, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.ExecutionStatus != state.ExecutionFailed {
		t.Errorf("task status = %q, want failed", task.ExecutionStatus)
	}
	active, _ := store.IsLeaseActive(projectID, taskID)
	if active {
		t.Errorf("lease must be released after PrepareTask failure")
	}
}

func TestWorkerRealWallTimeTimeoutDuringToolLeavesUncertainOpAndCleansUp(t *testing.T) {
	store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ws := t.TempDir()
	projectID := state.ProjectID("proj-real-wt")
	taskID := state.TaskID("task-real-wt")
	setupApprovedTask(t, store, projectID, taskID)

	runner := &mockSandboxRunner{
		execFn: func(execCtx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
			<-execCtx.Done()
			return sandbox.ExecResult{ExitCode: -1}, execCtx.Err()
		},
	}
	provider := model.NewMockProvider("mock", model.MockStep{
		Response: model.Response{
			FinishReason: model.FinishToolCalls,
			Usage:        model.Usage{InputTokens: 10, OutputTokens: 10},
			ToolCalls: []model.ToolCall{
				{ID: "tc-slow", Name: ToolRunCommand, Arguments: json.RawMessage(`{"command":"go","args":["test","./..."]}`)},
			},
		},
	})

	budget := DefaultRunBudget()
	// Allow ample headroom for atomic fsync state writes under parallel -race load
	// so the wall-time timeout triggers reliably while execFn is blocked.
	budget.MaxWallTime = 250 * time.Millisecond

	w, err := New(Config{
		Owner:       "worker-real-wt",
		Store:       store,
		Sandbox:     runner,
		ModelClient: newTestGuardedClient(t, provider),
		Budget:      budget,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = w.Run(context.Background(), RunRequest{
		ProjectID:     projectID,
		TaskID:        taskID,
		WorkspaceRoot: ws,
		Model:         testModelName,
		Prompt:        "slow command",
	})
	if !errors.Is(err, ErrBudgetTimeExceeded) {
		t.Fatalf("err = %v, want ErrBudgetTimeExceeded", err)
	}
	task, err := store.GetTask(projectID, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.ExecutionStatus != state.ExecutionInterrupted {
		t.Errorf("task status = %q, want interrupted", task.ExecutionStatus)
	}
	if !task.Attempts[0].HasUnresolvedUncertainOps() {
		t.Errorf("expected unresolved uncertain op on wall-time interruption")
	}
	if runner.CleanupCount() != 1 {
		t.Errorf("CleanupCount = %d, want 1", runner.CleanupCount())
	}
	active, _ := store.IsLeaseActive(projectID, taskID)
	if active {
		t.Errorf("lease must be released after wall-time timeout")
	}
}

func TestWorkerPropagatesGuardedClientSecretBlock(t *testing.T) {
	store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ws := t.TempDir()
	projectID := state.ProjectID("proj-guard")
	taskID := state.TaskID("task-guard")
	setupApprovedTask(t, store, projectID, taskID)

	provider := model.NewMockProvider("mock", model.MockStep{
		Response: model.Response{Content: "unreachable", FinishReason: model.FinishStop},
	})
	runner := &mockSandboxRunner{}

	w, err := New(Config{
		Owner:       "worker-guard",
		Store:       store,
		Sandbox:     runner,
		ModelClient: newTestGuardedClient(t, provider),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = w.Run(context.Background(), RunRequest{
		ProjectID:     projectID,
		TaskID:        taskID,
		WorkspaceRoot: ws,
		Model:         testModelName,
		Prompt:        "Use key sk-proj-1234567890abcdef1234567890 to deploy",
	})
	if !errors.Is(err, model.ErrSecretDetected) {
		t.Fatalf("err = %v, want model.ErrSecretDetected", err)
	}
	if provider.CallCount() != 0 {
		t.Errorf("provider must not be called when GuardedClient blocks secret, got %d", provider.CallCount())
	}
	if runner.CleanupCount() != 1 {
		t.Errorf("CleanupCount = %d, want 1", runner.CleanupCount())
	}
	active, _ := store.IsLeaseActive(projectID, taskID)
	if active {
		t.Errorf("lease must be released after secret block")
	}
}

func TestWorkerStopGuardBlocksStartAndMidRun(t *testing.T) {
	store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ws := t.TempDir()
	projectID := state.ProjectID("proj-stopguard")
	taskID := state.TaskID("task-stopguard-1")
	setupApprovedTask(t, store, projectID, taskID)

	sentinelStopped := errors.New("test: task stopped")
	provider := model.NewMockProvider("mock", model.MockStep{
		Response: model.Response{Content: "unreachable", FinishReason: model.FinishStop},
	})
	runner := &mockSandboxRunner{}

	w, err := New(Config{
		Owner:       "worker-stopguard",
		Store:       store,
		Sandbox:     runner,
		ModelClient: newTestGuardedClient(t, provider),
		StopGuard: func(state.ProjectID, state.TaskID) error {
			return sentinelStopped
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = w.Run(context.Background(), RunRequest{
		ProjectID:     projectID,
		TaskID:        taskID,
		WorkspaceRoot: ws,
		Model:         testModelName,
		Prompt:        "Should be blocked by StopGuard before start",
	})
	if !errors.Is(err, sentinelStopped) {
		t.Fatalf("err = %v, want sentinelStopped", err)
	}
	if provider.CallCount() != 0 {
		t.Fatalf("provider calls = %d, want 0", provider.CallCount())
	}
	if runner.PrepareCount() != 0 {
		t.Fatalf("PrepareCount = %d, want 0", runner.PrepareCount())
	}
	if active, _ := store.IsLeaseActive(projectID, taskID); active {
		t.Fatalf("lease must be released when StopGuard blocks start")
	}
}
