package recovery

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
)

type fakeProcessInspector struct {
	mu           sync.Mutex
	alive        map[int]bool
	inspectErr   map[int]error
	terminateErr map[int]error
	terminated   []int
}

func newFakeProcessInspector() *fakeProcessInspector {
	return &fakeProcessInspector{
		alive:        make(map[int]bool),
		inspectErr:   make(map[int]error),
		terminateErr: make(map[int]error),
	}
}

func (f *fakeProcessInspector) IsProcessAlive(_ context.Context, pid int) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.inspectErr[pid]; ok {
		return false, err
	}
	return f.alive[pid], nil
}

func (f *fakeProcessInspector) TerminateProcess(_ context.Context, pid int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.terminateErr[pid]; ok {
		return err
	}
	f.alive[pid] = false
	f.terminated = append(f.terminated, pid)
	return nil
}

func (f *fakeProcessInspector) terminatedPIDs() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]int, len(f.terminated))
	copy(out, f.terminated)
	return out
}

type fakeSandboxRunner struct {
	mu           sync.Mutex
	cleanupCalls []string
	stopCalls    int
	cleanupErr   error
	stopErr      error
}

var _ sandbox.Runner = (*fakeSandboxRunner)(nil)

func (f *fakeSandboxRunner) PrepareTask(context.Context, sandbox.TaskPrepareRequest) (sandbox.PreparedTask, error) {
	return sandbox.PreparedTask{}, nil
}

func (f *fakeSandboxRunner) Exec(context.Context, sandbox.ExecRequest) (sandbox.ExecResult, error) {
	return sandbox.ExecResult{}, nil
}

func (f *fakeSandboxRunner) Stop(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalls++
	return f.stopErr
}

func (f *fakeSandboxRunner) Cleanup(_ context.Context, taskID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleanupCalls = append(f.cleanupCalls, taskID)
	return f.cleanupErr
}

type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func newManualClock(t time.Time) *manualClock {
	return &manualClock{now: t.UTC()}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func seedRunningTask(
	t *testing.T,
	store *state.FileStore,
	projectID state.ProjectID,
	taskID state.TaskID,
	attemptID state.AttemptID,
) state.Task {
	t.Helper()

	if _, err := store.CreateTask(state.Task{
		ID:        taskID,
		ProjectID: projectID,
		Title:     "Recovery test task " + string(taskID),
	}, "human-op"); err != nil {
		t.Fatalf("CreateTask(%s) error: %v", taskID, err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionPlanning, "plan", "worker"); err != nil {
		t.Fatalf("transition planning error: %v", err)
	}
	planHash := state.ComputeSHA256([]byte("plan-v1-" + string(taskID)))
	plan, err := store.RecordPlan(projectID, taskID, state.PlanRevision{
		Summary:     "Implement recovery safely",
		ContentHash: planHash,
	}, "worker")
	if err != nil {
		t.Fatalf("RecordPlan error: %v", err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionAwaitingPlanApproval, "await approval", "worker"); err != nil {
		t.Fatalf("transition awaiting_plan_approval error: %v", err)
	}
	if _, err := store.RecordApproval(projectID, taskID, state.Approval{
		ID:          state.ApprovalID("app-" + string(taskID)),
		Scope:       state.ApprovalScopePlan,
		Approver:    "seto",
		ActorType:   state.ActorHuman,
		PlanVersion: plan.Version,
		PlanHash:    plan.ContentHash,
		Decision:    state.DecisionApproved,
		Reason:      "approved for test",
	}); err != nil {
		t.Fatalf("RecordApproval error: %v", err)
	}
	if _, err := store.StartAttempt(projectID, taskID, state.StartAttemptInput{
		AttemptID: attemptID,
		Actor:     "worker-1",
	}); err != nil {
		t.Fatalf("StartAttempt error: %v", err)
	}
	task, err := store.GetTask(projectID, taskID)
	if err != nil {
		t.Fatalf("GetTask error: %v", err)
	}
	return task
}

func assertHostAvailabilityNote(t *testing.T, note string) {
	t.Helper()
	lower := strings.ToLower(note)
	if !strings.Contains(lower, "suspend") || !strings.Contains(lower, "powered off") {
		t.Fatalf("HostAvailabilityNote must explicitly mention host suspension and power off, got %q", note)
	}
}

func TestReconcileNoopForNonActiveStates(t *testing.T) {
	root := t.TempDir()
	clk := newManualClock(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))

	store, err := state.NewFileStore(root, state.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore error: %v", err)
	}
	cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
	if err != nil {
		t.Fatalf("NewCheckpointStore error: %v", err)
	}
	sb := &fakeSandboxRunner{}
	inspector := newFakeProcessInspector()
	rec, err := NewReconciler(store, cpStore, sb, inspector, clk.Now)
	if err != nil {
		t.Fatalf("NewReconciler error: %v", err)
	}

	if _, err := store.CreateTask(state.Task{
		ID:        "task-queued",
		ProjectID: "proj-noop",
		Title:     "Queued task",
	}, "human"); err != nil {
		t.Fatalf("CreateTask error: %v", err)
	}

	outcome, err := rec.ReconcileTask(context.Background(), "proj-noop", "task-queued", 30*time.Second)
	if err != nil {
		t.Fatalf("ReconcileTask error: %v", err)
	}
	if outcome.Action != ActionNoop {
		t.Fatalf("expected ActionNoop, got %s", outcome.Action)
	}
	if outcome.PreviousStatus != state.ExecutionQueued || outcome.NewStatus != state.ExecutionQueued {
		t.Fatalf("expected queued -> queued, got %s -> %s", outcome.PreviousStatus, outcome.NewStatus)
	}
	assertHostAvailabilityNote(t, outcome.HostAvailabilityNote)

	events, err := store.ListEvents("proj-noop")
	if err != nil {
		t.Fatalf("ListEvents error: %v", err)
	}
	found := false
	for _, ev := range events {
		if ev.Type == "recovery_reconciled" && ev.TaskID == "task-queued" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected durable recovery_reconciled audit event")
	}
}

func TestReconcileActiveHealthyWorkerPreventsDuplicateExecution(t *testing.T) {
	root := t.TempDir()
	clk := newManualClock(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))

	store, err := state.NewFileStore(root, state.WithClock(clk.Now), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore error: %v", err)
	}
	cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
	if err != nil {
		t.Fatalf("NewCheckpointStore error: %v", err)
	}
	sb := &fakeSandboxRunner{}
	inspector := newFakeProcessInspector()
	inspector.alive[5001] = true

	rec, err := NewReconciler(store, cpStore, sb, inspector, clk.Now)
	if err != nil {
		t.Fatalf("NewReconciler error: %v", err)
	}

	seedRunningTask(t, store, "proj-active", "task-1", "att-1")
	lease, err := store.AcquireLease("proj-active", "task-1", "worker-1", 60*time.Second)
	if err != nil {
		t.Fatalf("AcquireLease error: %v", err)
	}
	if _, err := cpStore.SaveCheckpoint(Checkpoint{
		ProjectID:       "proj-active",
		TaskID:          "task-1",
		AttemptID:       "att-1",
		Step:            2,
		Owner:           "worker-1",
		LeaseToken:      lease.Token,
		PID:             5001,
		LastHeartbeatAt: clk.Now(),
		SavedAt:         clk.Now(),
	}); err != nil {
		t.Fatalf("SaveCheckpoint error: %v", err)
	}

	clk.Advance(10 * time.Second)

	outcome, err := rec.ReconcileTask(context.Background(), "proj-active", "task-1", 30*time.Second)
	if err != nil {
		t.Fatalf("ReconcileTask error: %v", err)
	}
	if outcome.Action != ActionStillActive {
		t.Fatalf("expected ActionStillActive, got %s (%s)", outcome.Action, outcome.Reason)
	}
	if outcome.NewStatus != state.ExecutionRunning {
		t.Fatalf("expected task to remain running, got %s", outcome.NewStatus)
	}
	if len(inspector.terminatedPIDs()) != 0 {
		t.Fatalf("healthy worker process must not be terminated")
	}
	if len(sb.cleanupCalls) != 0 {
		t.Fatalf("healthy worker sandbox must not be cleaned")
	}
	assertHostAvailabilityNote(t, outcome.HostAvailabilityNote)

	// Duplicate worker trying to resume MUST be blocked.
	_, resumeOutcome, err := rec.VerifyBeforeResume(context.Background(), "proj-active", "task-1", "worker-duplicate", 30*time.Second)
	if !errors.Is(err, ErrTaskStillActive) {
		t.Fatalf("VerifyBeforeResume expected ErrTaskStillActive, got %v (outcome=%+v)", err, resumeOutcome)
	}
	inspected, err := store.InspectLease("proj-active", "task-1")
	if err != nil {
		t.Fatalf("InspectLease error: %v", err)
	}
	if inspected.Owner != "worker-1" {
		t.Fatalf("active lease owner must stay worker-1, got %q", inspected.Owner)
	}
}

func TestReconcileHostSuspensionSimulationAndCleanResume(t *testing.T) {
	root := t.TempDir()
	clk := newManualClock(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))

	store, err := state.NewFileStore(root, state.WithClock(clk.Now), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore error: %v", err)
	}
	cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
	if err != nil {
		t.Fatalf("NewCheckpointStore error: %v", err)
	}
	sb := &fakeSandboxRunner{}
	inspector := newFakeProcessInspector()
	inspector.alive[6001] = false

	rec, err := NewReconciler(store, cpStore, sb, inspector, clk.Now)
	if err != nil {
		t.Fatalf("NewReconciler error: %v", err)
	}

	seedRunningTask(t, store, "proj-sleep", "task-1", "att-1")
	lease, err := store.AcquireLease("proj-sleep", "task-1", "worker-1", 60*time.Second)
	if err != nil {
		t.Fatalf("AcquireLease error: %v", err)
	}
	if _, err := cpStore.SaveCheckpoint(Checkpoint{
		ProjectID:       "proj-sleep",
		TaskID:          "task-1",
		AttemptID:       "att-1",
		Step:            4,
		Owner:           "worker-1",
		LeaseToken:      lease.Token,
		PID:             6001,
		LastHeartbeatAt: clk.Now(),
		SavedAt:         clk.Now(),
		WorkspaceSHA:    "abc123",
	}); err != nil {
		t.Fatalf("SaveCheckpoint error: %v", err)
	}

	// Simulate MacBook lid closed / host suspended for 3 hours.
	clk.Advance(3 * time.Hour)

	outcome, err := rec.ReconcileTask(context.Background(), "proj-sleep", "task-1", 45*time.Second)
	if err != nil {
		t.Fatalf("ReconcileTask error: %v", err)
	}
	if outcome.Action != ActionSafeResume {
		t.Fatalf("expected ActionSafeResume after clean host suspend, got %s (%s)", outcome.Action, outcome.Reason)
	}
	if outcome.PreviousStatus != state.ExecutionRunning || outcome.NewStatus != state.ExecutionInterrupted {
		t.Fatalf("expected running -> interrupted, got %s -> %s", outcome.PreviousStatus, outcome.NewStatus)
	}
	if !outcome.SandboxCleaned {
		t.Fatalf("expected SandboxCleaned == true")
	}
	if len(sb.cleanupCalls) != 1 || sb.cleanupCalls[0] != "task-1" {
		t.Fatalf("expected sandbox Cleanup(task-1), got %v", sb.cleanupCalls)
	}
	assertHostAvailabilityNote(t, outcome.HostAvailabilityNote)

	task, err := store.GetTask("proj-sleep", "task-1")
	if err != nil {
		t.Fatalf("GetTask error: %v", err)
	}
	if task.ExecutionStatus != state.ExecutionInterrupted {
		t.Fatalf("interrupted task must NEVER become completed; got %s", task.ExecutionStatus)
	}

	// VerifyBeforeResume must succeed and acquire a brand-new durable lease.
	newLease, resumeOutcome, err := rec.VerifyBeforeResume(context.Background(), "proj-sleep", "task-1", "worker-resumed", 60*time.Second)
	if err != nil {
		t.Fatalf("VerifyBeforeResume error: %v", err)
	}
	if resumeOutcome.Action != ActionSafeResume {
		t.Fatalf("expected ActionSafeResume, got %s", resumeOutcome.Action)
	}
	if newLease.Owner != "worker-resumed" || newLease.Token == lease.Token {
		t.Fatalf("expected fresh lease for worker-resumed, got %+v", newLease)
	}
}

func TestReconcileWorkerCrashAndRebootReopenFromDisk(t *testing.T) {
	root := t.TempDir()
	clk := newManualClock(time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC))

	store1, err := state.NewFileStore(root, state.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore #1 error: %v", err)
	}
	cpStore1, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
	if err != nil {
		t.Fatalf("NewCheckpointStore #1 error: %v", err)
	}

	seedRunningTask(t, store1, "proj-reboot", "task-crash", "att-1")
	lease, err := store1.AcquireLease("proj-reboot", "task-crash", "worker-before-crash", 30*time.Second)
	if err != nil {
		t.Fatalf("AcquireLease error: %v", err)
	}
	if _, err := cpStore1.SaveCheckpoint(Checkpoint{
		ProjectID:       "proj-reboot",
		TaskID:          "task-crash",
		AttemptID:       "att-1",
		Step:            2,
		Owner:           "worker-before-crash",
		LeaseToken:      lease.Token,
		PID:             9001,
		LastHeartbeatAt: clk.Now(),
		SavedAt:         clk.Now(),
	}); err != nil {
		t.Fatalf("SaveCheckpoint error: %v", err)
	}

	// Simulate worker crash + host reboot 2 minutes later: reopen fresh stores from disk.
	clk.Advance(2 * time.Minute)
	store2, err := state.NewFileStore(root, state.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore #2 (post-reboot) error: %v", err)
	}
	cpStore2, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
	if err != nil {
		t.Fatalf("NewCheckpointStore #2 (post-reboot) error: %v", err)
	}
	sb := &fakeSandboxRunner{}
	inspector := newFakeProcessInspector()
	inspector.alive[9001] = false

	rec, err := NewReconciler(store2, cpStore2, sb, inspector, clk.Now)
	if err != nil {
		t.Fatalf("NewReconciler error: %v", err)
	}

	outcome, err := rec.ReconcileTask(context.Background(), "proj-reboot", "task-crash", 30*time.Second)
	if err != nil {
		t.Fatalf("ReconcileTask post-reboot error: %v", err)
	}
	if outcome.Action != ActionSafeResume {
		t.Fatalf("expected ActionSafeResume after clean crash/reboot, got %s (%s)", outcome.Action, outcome.Reason)
	}
	if outcome.NewStatus != state.ExecutionInterrupted {
		t.Fatalf("expected ExecutionInterrupted, got %s", outcome.NewStatus)
	}

	reloaded, err := store2.GetTask("proj-reboot", "task-crash")
	if err != nil {
		t.Fatalf("GetTask after reconcile error: %v", err)
	}
	if reloaded.ExecutionStatus != state.ExecutionInterrupted {
		t.Fatalf("persisted task must be interrupted, got %s", reloaded.ExecutionStatus)
	}
}

func TestReconcileNetworkDisconnectWithUnresolvedUncertainOpEscalates(t *testing.T) {
	root := t.TempDir()
	clk := newManualClock(time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))

	store, err := state.NewFileStore(root, state.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore error: %v", err)
	}
	cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
	if err != nil {
		t.Fatalf("NewCheckpointStore error: %v", err)
	}
	sb := &fakeSandboxRunner{}
	inspector := newFakeProcessInspector()

	rec, err := NewReconciler(store, cpStore, sb, inspector, clk.Now)
	if err != nil {
		t.Fatalf("NewReconciler error: %v", err)
	}

	seedRunningTask(t, store, "proj-net", "task-disc", "att-1")
	if _, err := store.RecordUncertainOp("proj-net", "task-disc", "att-1", state.UncertainOperation{
		ID:      "op-gh-pr-1",
		Kind:    "write_file",
		Intent:  "write config before network disconnect",
		Outcome: state.OutcomeUnknown,
	}, "worker-1"); err != nil {
		t.Fatalf("RecordUncertainOp error: %v", err)
	}
	if _, err := store.TransitionExecution("proj-net", "task-disc", state.ExecutionInterrupted, "network disconnect", "worker-1"); err != nil {
		t.Fatalf("TransitionExecution interrupted error: %v", err)
	}
	if _, err := cpStore.SaveCheckpoint(Checkpoint{
		ProjectID:       "proj-net",
		TaskID:          "task-disc",
		AttemptID:       "att-1",
		Step:            3,
		Owner:           "worker-1",
		LastHeartbeatAt: clk.Now(),
		SavedAt:         clk.Now(),
		PendingOpID:     "op-cp-extra",
	}); err != nil {
		t.Fatalf("SaveCheckpoint error: %v", err)
	}

	clk.Advance(5 * time.Minute)

	outcome, err := rec.ReconcileTask(context.Background(), "proj-net", "task-disc", 30*time.Second)
	if err != nil {
		t.Fatalf("ReconcileTask error: %v", err)
	}
	if outcome.Action != ActionEscalateHuman {
		t.Fatalf("expected ActionEscalateHuman with unresolved uncertain ops, got %s", outcome.Action)
	}
	if outcome.NewStatus != state.ExecutionInterrupted {
		t.Fatalf("interrupted task must stay interrupted (never completed), got %s", outcome.NewStatus)
	}
	if len(outcome.UnresolvedUncertainOps) != 2 ||
		outcome.UnresolvedUncertainOps[0] != "op-cp-extra" ||
		outcome.UnresolvedUncertainOps[1] != "op-gh-pr-1" {
		t.Fatalf("expected both unresolved uncertain ops [op-cp-extra op-gh-pr-1], got %v", outcome.UnresolvedUncertainOps)
	}
	assertHostAvailabilityNote(t, outcome.HostAvailabilityNote)

	// VerifyBeforeResume MUST forbid blind resume!
	if _, _, err := rec.VerifyBeforeResume(context.Background(), "proj-net", "task-disc", "worker-2", 60*time.Second); !errors.Is(err, ErrHumanEscalationRequired) {
		t.Fatalf("VerifyBeforeResume expected ErrHumanEscalationRequired, got %v", err)
	}
	active, err := store.IsLeaseActive("proj-net", "task-disc")
	if err != nil {
		t.Fatalf("IsLeaseActive error: %v", err)
	}
	if active {
		t.Fatalf("lease must NOT be acquired when escalation is required")
	}

	// Once human resolves the uncertain op and clears the stale pending checkpoint op, resume becomes safe.
	if _, err := store.ResolveUncertainOp("proj-net", "task-disc", "att-1", "op-gh-pr-1", state.OutcomeConfirmedNotApplied, "verified clean", "human"); err != nil {
		t.Fatalf("ResolveUncertainOp error: %v", err)
	}
	if err := cpStore.ClearCheckpoint("proj-net", "task-disc"); err != nil {
		t.Fatalf("ClearCheckpoint error: %v", err)
	}

	lease, resumed, err := rec.VerifyBeforeResume(context.Background(), "proj-net", "task-disc", "worker-2", 60*time.Second)
	if err != nil {
		t.Fatalf("VerifyBeforeResume after resolution error: %v", err)
	}
	if resumed.Action != ActionSafeResume || lease.Owner != "worker-2" {
		t.Fatalf("expected safe resume after op resolution, got outcome=%+v lease=%+v", resumed, lease)
	}
}

func TestReconcileLiveOrphanProcessAfterLeaseExpiry(t *testing.T) {
	t.Run("terminated cleanly quarantines orphan", func(t *testing.T) {
		root := t.TempDir()
		clk := newManualClock(time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC))

		store, err := state.NewFileStore(root, state.WithClock(clk.Now))
		if err != nil {
			t.Fatalf("NewFileStore error: %v", err)
		}
		cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
		if err != nil {
			t.Fatalf("NewCheckpointStore error: %v", err)
		}
		sb := &fakeSandboxRunner{}
		inspector := newFakeProcessInspector()
		inspector.alive[7777] = true

		rec, err := NewReconciler(store, cpStore, sb, inspector, clk.Now)
		if err != nil {
			t.Fatalf("NewReconciler error: %v", err)
		}

		seedRunningTask(t, store, "proj-orphan", "task-clean", "att-1")
		lease, err := store.AcquireLease("proj-orphan", "task-clean", "worker-1", 30*time.Second)
		if err != nil {
			t.Fatalf("AcquireLease error: %v", err)
		}
		if _, err := cpStore.SaveCheckpoint(Checkpoint{
			ProjectID:       "proj-orphan",
			TaskID:          "task-clean",
			AttemptID:       "att-1",
			Step:            5,
			Owner:           "worker-1",
			LeaseToken:      lease.Token,
			PID:             7777,
			LastHeartbeatAt: clk.Now(),
			SavedAt:         clk.Now(),
		}); err != nil {
			t.Fatalf("SaveCheckpoint error: %v", err)
		}

		clk.Advance(2 * time.Minute)

		outcome, err := rec.ReconcileTask(context.Background(), "proj-orphan", "task-clean", 30*time.Second)
		if err != nil {
			t.Fatalf("ReconcileTask error: %v", err)
		}
		if outcome.Action != ActionQuarantineOrphan {
			t.Fatalf("expected ActionQuarantineOrphan, got %s (%s)", outcome.Action, outcome.Reason)
		}
		if !outcome.OrphanTerminated {
			t.Fatalf("expected OrphanTerminated == true")
		}
		if !outcome.SandboxCleaned || sb.stopCalls != 1 {
			t.Fatalf("expected sandbox cleaned and stopped after orphan termination, got cleaned=%v stops=%d", outcome.SandboxCleaned, sb.stopCalls)
		}
		if outcome.NewStatus != state.ExecutionInterrupted {
			t.Fatalf("expected ExecutionInterrupted, got %s", outcome.NewStatus)
		}
		pids := inspector.terminatedPIDs()
		if len(pids) != 1 || pids[0] != 7777 {
			t.Fatalf("expected PID 7777 to be terminated, got %v", pids)
		}

		// Subsequent reconcile once orphan is dead confirms safe resume is possible.
		second, err := rec.ReconcileTask(context.Background(), "proj-orphan", "task-clean", 30*time.Second)
		if err != nil {
			t.Fatalf("second ReconcileTask error: %v", err)
		}
		if second.Action != ActionSafeResume {
			t.Fatalf("expected ActionSafeResume after orphan is confirmed dead, got %s", second.Action)
		}
	})

	t.Run("termination failure transitions to unknown and escalates", func(t *testing.T) {
		root := t.TempDir()
		clk := newManualClock(time.Date(2026, 12, 15, 13, 30, 0, 0, time.UTC))

		store, err := state.NewFileStore(root, state.WithClock(clk.Now))
		if err != nil {
			t.Fatalf("NewFileStore error: %v", err)
		}
		cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
		if err != nil {
			t.Fatalf("NewCheckpointStore error: %v", err)
		}
		sb := &fakeSandboxRunner{}
		inspector := newFakeProcessInspector()
		inspector.alive[8888] = true
		inspector.terminateErr[8888] = errors.New("operation not permitted")

		rec, err := NewReconciler(store, cpStore, sb, inspector, clk.Now)
		if err != nil {
			t.Fatalf("NewReconciler error: %v", err)
		}

		seedRunningTask(t, store, "proj-orphan", "task-stuck", "att-1")
		lease, err := store.AcquireLease("proj-orphan", "task-stuck", "worker-1", 30*time.Second)
		if err != nil {
			t.Fatalf("AcquireLease error: %v", err)
		}
		if _, err := cpStore.SaveCheckpoint(Checkpoint{
			ProjectID:       "proj-orphan",
			TaskID:          "task-stuck",
			AttemptID:       "att-1",
			Step:            5,
			Owner:           "worker-1",
			LeaseToken:      lease.Token,
			PID:             8888,
			LastHeartbeatAt: clk.Now(),
			SavedAt:         clk.Now(),
		}); err != nil {
			t.Fatalf("SaveCheckpoint error: %v", err)
		}

		clk.Advance(2 * time.Minute)

		outcome, err := rec.ReconcileTask(context.Background(), "proj-orphan", "task-stuck", 30*time.Second)
		if err != nil {
			t.Fatalf("ReconcileTask error: %v", err)
		}
		if outcome.Action != ActionEscalateHuman {
			t.Fatalf("expected ActionEscalateHuman on orphan kill failure, got %s", outcome.Action)
		}
		if outcome.NewStatus != state.ExecutionUnknown {
			t.Fatalf("expected ExecutionUnknown on orphan kill failure, got %s", outcome.NewStatus)
		}
		if outcome.OrphanTerminated {
			t.Fatalf("expected OrphanTerminated == false")
		}

		// MUST NEVER allow duplicate resume while orphan could still be alive!
		if _, _, err := rec.VerifyBeforeResume(context.Background(), "proj-orphan", "task-stuck", "worker-2", 30*time.Second); !errors.Is(err, ErrHumanEscalationRequired) {
			t.Fatalf("VerifyBeforeResume expected ErrHumanEscalationRequired, got %v", err)
		}
	})
}

func TestReconcileSandboxCleanupFailureEscalates(t *testing.T) {
	root := t.TempDir()
	clk := newManualClock(time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC))

	store, err := state.NewFileStore(root, state.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore error: %v", err)
	}
	cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
	if err != nil {
		t.Fatalf("NewCheckpointStore error: %v", err)
	}
	sb := &fakeSandboxRunner{cleanupErr: errors.New("vm reset failed")}
	inspector := newFakeProcessInspector()

	rec, err := NewReconciler(store, cpStore, sb, inspector, clk.Now)
	if err != nil {
		t.Fatalf("NewReconciler error: %v", err)
	}

	seedRunningTask(t, store, "proj-sb", "task-1", "att-1")
	clk.Advance(5 * time.Minute)

	outcome, err := rec.ReconcileTask(context.Background(), "proj-sb", "task-1", 30*time.Second)
	if err != nil {
		t.Fatalf("ReconcileTask error: %v", err)
	}
	if outcome.Action != ActionEscalateHuman {
		t.Fatalf("expected ActionEscalateHuman on sandbox cleanup failure, got %s", outcome.Action)
	}
	if outcome.NewStatus != state.ExecutionUnknown {
		t.Fatalf("expected ExecutionUnknown on sandbox cleanup failure, got %s", outcome.NewStatus)
	}
	if outcome.SandboxCleaned {
		t.Fatalf("expected SandboxCleaned == false")
	}
	if sb.stopCalls != 1 {
		t.Fatalf("expected fallback Stop() attempt when Cleanup fails, got %d", sb.stopCalls)
	}
}

func TestReconcileInvalidatedPlanApprovalAndPlanningEscalates(t *testing.T) {
	root := t.TempDir()
	clk := newManualClock(time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC))

	store, err := state.NewFileStore(root, state.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore error: %v", err)
	}
	cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
	if err != nil {
		t.Fatalf("NewCheckpointStore error: %v", err)
	}
	sb := &fakeSandboxRunner{}
	rec, err := NewReconciler(store, cpStore, sb, newFakeProcessInspector(), clk.Now)
	if err != nil {
		t.Fatalf("NewReconciler error: %v", err)
	}

	// Task with superseded plan revision (approval invalidated).
	seedRunningTask(t, store, "proj-plan", "task-stale-plan", "att-1")
	if _, err := store.RecordPlan("proj-plan", "task-stale-plan", state.PlanRevision{
		Summary:     "Revised plan v2 without approval",
		ContentHash: state.ComputeSHA256([]byte("plan-v2")),
	}, "worker-1"); err != nil {
		t.Fatalf("RecordPlan v2 error: %v", err)
	}

	outcome, err := rec.ReconcileTask(context.Background(), "proj-plan", "task-stale-plan", 30*time.Second)
	if err != nil {
		t.Fatalf("ReconcileTask error: %v", err)
	}
	if outcome.Action != ActionEscalateHuman {
		t.Fatalf("expected ActionEscalateHuman when plan approval is invalidated, got %s", outcome.Action)
	}
	if outcome.NewStatus != state.ExecutionInterrupted {
		t.Fatalf("expected ExecutionInterrupted, got %s", outcome.NewStatus)
	}

	// Task interrupted in planning state (no approved plan).
	if _, err := store.CreateTask(state.Task{
		ID:        "task-planning",
		ProjectID: "proj-plan",
		Title:     "Still planning",
	}, "human"); err != nil {
		t.Fatalf("CreateTask error: %v", err)
	}
	if _, err := store.TransitionExecution("proj-plan", "task-planning", state.ExecutionPlanning, "planning", "worker-1"); err != nil {
		t.Fatalf("TransitionExecution planning error: %v", err)
	}

	planOutcome, err := rec.ReconcileTask(context.Background(), "proj-plan", "task-planning", 30*time.Second)
	if err != nil {
		t.Fatalf("ReconcileTask planning error: %v", err)
	}
	if planOutcome.Action != ActionEscalateHuman || planOutcome.NewStatus != state.ExecutionInterrupted {
		t.Fatalf("expected planning -> interrupted + ActionEscalateHuman, got %+v", planOutcome)
	}
}

func TestReconcileProjectDeterministicOrder(t *testing.T) {
	root := t.TempDir()
	clk := newManualClock(time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC))

	store, err := state.NewFileStore(root, state.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore error: %v", err)
	}
	cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
	if err != nil {
		t.Fatalf("NewCheckpointStore error: %v", err)
	}
	sb := &fakeSandboxRunner{}
	inspector := newFakeProcessInspector()
	inspector.alive[101] = true

	rec, err := NewReconciler(store, cpStore, sb, inspector, clk.Now)
	if err != nil {
		t.Fatalf("NewReconciler error: %v", err)
	}

	// 1. Queued (Noop)
	if _, err := store.CreateTask(state.Task{ID: "t-1-queued", ProjectID: "proj-all", Title: "Q"}, "human"); err != nil {
		t.Fatalf("CreateTask error: %v", err)
	}
	clk.Advance(time.Second)

	// 2. Expired running (SafeResume)
	seedRunningTask(t, store, "proj-all", "t-2-expired", "att-2")
	if _, err := store.AcquireLease("proj-all", "t-2-expired", "worker-old", 10*time.Second); err != nil {
		t.Fatalf("AcquireLease error: %v", err)
	}
	clk.Advance(time.Second)

	// 3. Interrupted with unresolved op (EscalateHuman)
	seedRunningTask(t, store, "proj-all", "t-3-uncertain", "att-3")
	if _, err := store.RecordUncertainOp("proj-all", "t-3-uncertain", "att-3", state.UncertainOperation{
		ID:      "op-u1",
		Kind:    "run_command",
		Intent:  "apply migration",
		Outcome: state.OutcomeUnknown,
	}, "worker-old"); err != nil {
		t.Fatalf("RecordUncertainOp error: %v", err)
	}
	if _, err := store.TransitionExecution("proj-all", "t-3-uncertain", state.ExecutionInterrupted, "disconnect", "worker-old"); err != nil {
		t.Fatalf("TransitionExecution error: %v", err)
	}
	clk.Advance(time.Minute)

	// 4. Healthy active task (StillActive)
	seedRunningTask(t, store, "proj-all", "t-4-healthy", "att-4")
	lease4, err := store.AcquireLease("proj-all", "t-4-healthy", "worker-live", 5*time.Minute)
	if err != nil {
		t.Fatalf("AcquireLease healthy error: %v", err)
	}
	if _, err := cpStore.SaveCheckpoint(Checkpoint{
		ProjectID:       "proj-all",
		TaskID:          "t-4-healthy",
		AttemptID:       "att-4",
		Step:            1,
		Owner:           "worker-live",
		LeaseToken:      lease4.Token,
		PID:             101,
		LastHeartbeatAt: clk.Now(),
		SavedAt:         clk.Now(),
	}); err != nil {
		t.Fatalf("SaveCheckpoint healthy error: %v", err)
	}

	outcomes, err := rec.ReconcileProject(context.Background(), "proj-all", 30*time.Second)
	if err != nil {
		t.Fatalf("ReconcileProject error: %v", err)
	}
	if len(outcomes) != 4 {
		t.Fatalf("expected 4 outcomes, got %d", len(outcomes))
	}

	want := []struct {
		id     state.TaskID
		action ReconcileAction
	}{
		{"t-1-queued", ActionNoop},
		{"t-2-expired", ActionSafeResume},
		{"t-3-uncertain", ActionEscalateHuman},
		{"t-4-healthy", ActionStillActive},
	}
	for i, w := range want {
		if outcomes[i].TaskID != w.id || outcomes[i].Action != w.action {
			t.Fatalf("outcome[%d] = (%s, %s), want (%s, %s)", i, outcomes[i].TaskID, outcomes[i].Action, w.id, w.action)
		}
		assertHostAvailabilityNote(t, outcomes[i].HostAvailabilityNote)
	}
}

func TestVerifyBeforeResumeConcurrentOnlyOneWinner(t *testing.T) {
	root := t.TempDir()
	clk := newManualClock(time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC))

	store, err := state.NewFileStore(root, state.WithClock(clk.Now), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore error: %v", err)
	}
	cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
	if err != nil {
		t.Fatalf("NewCheckpointStore error: %v", err)
	}
	sb := &fakeSandboxRunner{}
	rec, err := NewReconciler(store, cpStore, sb, newFakeProcessInspector(), clk.Now)
	if err != nil {
		t.Fatalf("NewReconciler error: %v", err)
	}

	seedRunningTask(t, store, "proj-race", "task-1", "att-1")
	if _, err := store.TransitionExecution("proj-race", "task-1", state.ExecutionInterrupted, "suspend", "reconciler"); err != nil {
		t.Fatalf("TransitionExecution error: %v", err)
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners int
		blocked int
	)
	for _, owner := range []string{"worker-a", "worker-b"} {
		owner := owner
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := rec.VerifyBeforeResume(context.Background(), "proj-race", "task-1", owner, 60*time.Second)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				winners++
			} else {
				blocked++
			}
		}()
	}
	wg.Wait()

	if winners != 1 || blocked != 1 {
		t.Fatalf("expected exactly 1 winner and 1 blocked, got winners=%d blocked=%d", winners, blocked)
	}
}

func TestReconcilerValidationAndNilInspectorFailClosed(t *testing.T) {
	root := t.TempDir()
	clk := newManualClock(time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC))
	store, err := state.NewFileStore(root, state.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore error: %v", err)
	}
	cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
	if err != nil {
		t.Fatalf("NewCheckpointStore error: %v", err)
	}

	if _, err := NewReconciler(nil, cpStore, nil, nil, clk.Now); !errors.Is(err, ErrInvalidReconciler) {
		t.Fatalf("expected ErrInvalidReconciler for nil store, got %v", err)
	}
	if _, err := NewReconciler(store, nil, nil, nil, clk.Now); !errors.Is(err, ErrInvalidReconciler) {
		t.Fatalf("expected ErrInvalidReconciler for nil checkpoint store, got %v", err)
	}

	rec, err := NewReconciler(store, cpStore, nil, nil, clk.Now)
	if err != nil {
		t.Fatalf("NewReconciler error: %v", err)
	}

	if _, err := rec.ReconcileTask(context.Background(), "proj-v", "task-1", 0); !errors.Is(err, ErrInvalidReconciler) {
		t.Fatalf("expected ErrInvalidReconciler for non-positive staleThreshold, got %v", err)
	}
	if _, _, err := rec.VerifyBeforeResume(context.Background(), "proj-v", "task-1", "", 30*time.Second); !errors.Is(err, ErrInvalidReconciler) {
		t.Fatalf("expected ErrInvalidReconciler for empty owner, got %v", err)
	}
	if _, _, err := rec.VerifyBeforeResume(context.Background(), "proj-v", "task-1", "worker", 0); !errors.Is(err, ErrInvalidReconciler) {
		t.Fatalf("expected ErrInvalidReconciler for non-positive ttl, got %v", err)
	}

	// Nil inspector with a recorded PID must fail closed -> ExecutionUnknown + ActionEscalateHuman.
	seedRunningTask(t, store, "proj-v", "task-pid", "att-1")
	if _, err := cpStore.SaveCheckpoint(Checkpoint{
		ProjectID:       "proj-v",
		TaskID:          "task-pid",
		AttemptID:       "att-1",
		Step:            1,
		Owner:           "worker-1",
		PID:             3333,
		LastHeartbeatAt: clk.Now(),
		SavedAt:         clk.Now(),
	}); err != nil {
		t.Fatalf("SaveCheckpoint error: %v", err)
	}
	clk.Advance(time.Minute)

	outcome, err := rec.ReconcileTask(context.Background(), "proj-v", "task-pid", 30*time.Second)
	if err != nil {
		t.Fatalf("ReconcileTask error: %v", err)
	}
	if outcome.Action != ActionEscalateHuman || outcome.NewStatus != state.ExecutionUnknown {
		t.Fatalf("nil inspector with PID must fail closed to ExecutionUnknown + ActionEscalateHuman, got %+v", outcome)
	}

	// Cancelled context is rejected cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := rec.ReconcileProject(ctx, "proj-v", 30*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestReconcileEdgeCasesFailClosed(t *testing.T) {
	t.Run("active lease with stale heartbeat escalates and blocks duplicate resume", func(t *testing.T) {
		root := t.TempDir()
		clk := newManualClock(time.Date(2026, 12, 15, 19, 0, 0, 0, time.UTC))
		store, err := state.NewFileStore(root, state.WithClock(clk.Now))
		if err != nil {
			t.Fatalf("NewFileStore error: %v", err)
		}
		cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
		if err != nil {
			t.Fatalf("NewCheckpointStore error: %v", err)
		}
		inspector := newFakeProcessInspector()
		inspector.alive[4444] = true
		rec, err := NewReconciler(store, cpStore, &fakeSandboxRunner{}, inspector, clk.Now)
		if err != nil {
			t.Fatalf("NewReconciler error: %v", err)
		}

		seedRunningTask(t, store, "proj-edge", "task-hung", "att-1")
		lease, err := store.AcquireLease("proj-edge", "task-hung", "worker-1", 5*time.Minute)
		if err != nil {
			t.Fatalf("AcquireLease error: %v", err)
		}
		if _, err := cpStore.SaveCheckpoint(Checkpoint{
			ProjectID:       "proj-edge",
			TaskID:          "task-hung",
			AttemptID:       "att-1",
			Step:            2,
			Owner:           "worker-1",
			LeaseToken:      lease.Token,
			PID:             4444,
			LastHeartbeatAt: clk.Now(),
			SavedAt:         clk.Now(),
		}); err != nil {
			t.Fatalf("SaveCheckpoint error: %v", err)
		}

		// Heartbeat is stale (1m > 30s), while lease is still active (5m).
		clk.Advance(time.Minute)
		outcome, err := rec.ReconcileTask(context.Background(), "proj-edge", "task-hung", 30*time.Second)
		if err != nil {
			t.Fatalf("ReconcileTask error: %v", err)
		}
		if outcome.Action != ActionEscalateHuman || outcome.NewStatus != state.ExecutionInterrupted {
			t.Fatalf("expected ActionEscalateHuman + ExecutionInterrupted, got %+v", outcome)
		}
	})

	t.Run("process inspector error and orphan sandbox stop failure transition to unknown", func(t *testing.T) {
		root := t.TempDir()
		clk := newManualClock(time.Date(2026, 12, 15, 19, 30, 0, 0, time.UTC))
		store, err := state.NewFileStore(root, state.WithClock(clk.Now))
		if err != nil {
			t.Fatalf("NewFileStore error: %v", err)
		}
		cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
		if err != nil {
			t.Fatalf("NewCheckpointStore error: %v", err)
		}

		inspector := newFakeProcessInspector()
		inspector.inspectErr[5555] = errors.New("procfs unreadable")
		rec, err := NewReconciler(store, cpStore, &fakeSandboxRunner{}, inspector, clk.Now)
		if err != nil {
			t.Fatalf("NewReconciler error: %v", err)
		}

		seedRunningTask(t, store, "proj-edge2", "task-inspect-err", "att-1")
		if _, err := cpStore.SaveCheckpoint(Checkpoint{
			ProjectID:       "proj-edge2",
			TaskID:          "task-inspect-err",
			AttemptID:       "att-1",
			Step:            1,
			Owner:           "worker-1",
			PID:             5555,
			LastHeartbeatAt: clk.Now(),
			SavedAt:         clk.Now(),
		}); err != nil {
			t.Fatalf("SaveCheckpoint error: %v", err)
		}
		clk.Advance(time.Minute)

		out1, err := rec.ReconcileTask(context.Background(), "proj-edge2", "task-inspect-err", 30*time.Second)
		if err != nil {
			t.Fatalf("ReconcileTask error: %v", err)
		}
		if out1.Action != ActionEscalateHuman || out1.NewStatus != state.ExecutionUnknown {
			t.Fatalf("expected ActionEscalateHuman + ExecutionUnknown, got %+v", out1)
		}

		// Orphan kill succeeds, but sandbox Stop fails -> ExecutionUnknown + ActionEscalateHuman.
		inspector2 := newFakeProcessInspector()
		inspector2.alive[6666] = true
		sbStopFail := &fakeSandboxRunner{stopErr: errors.New("lima stop timeout")}
		rec2, err := NewReconciler(store, cpStore, sbStopFail, inspector2, clk.Now)
		if err != nil {
			t.Fatalf("NewReconciler #2 error: %v", err)
		}
		seedRunningTask(t, store, "proj-edge2", "task-stop-err", "att-2")
		if _, err := cpStore.SaveCheckpoint(Checkpoint{
			ProjectID:       "proj-edge2",
			TaskID:          "task-stop-err",
			AttemptID:       "att-2",
			Step:            1,
			Owner:           "worker-1",
			PID:             6666,
			LastHeartbeatAt: clk.Now(),
			SavedAt:         clk.Now(),
		}); err != nil {
			t.Fatalf("SaveCheckpoint #2 error: %v", err)
		}
		clk.Advance(time.Minute)

		out2, err := rec2.ReconcileTask(context.Background(), "proj-edge2", "task-stop-err", 30*time.Second)
		if err != nil {
			t.Fatalf("ReconcileTask #2 error: %v", err)
		}
		if out2.Action != ActionEscalateHuman || out2.NewStatus != state.ExecutionUnknown || out2.SandboxCleaned {
			t.Fatalf("expected ActionEscalateHuman + ExecutionUnknown + SandboxCleaned=false, got %+v", out2)
		}
	})

	t.Run("resolved checkpoint pending op allows safe resume and noop blocks resume", func(t *testing.T) {
		root := t.TempDir()
		clk := newManualClock(time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC))
		store, err := state.NewFileStore(root, state.WithClock(clk.Now))
		if err != nil {
			t.Fatalf("NewFileStore error: %v", err)
		}
		cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
		if err != nil {
			t.Fatalf("NewCheckpointStore error: %v", err)
		}
		rec, err := NewReconciler(store, cpStore, &fakeSandboxRunner{}, newFakeProcessInspector(), clk.Now)
		if err != nil {
			t.Fatalf("NewReconciler error: %v", err)
		}

		seedRunningTask(t, store, "proj-edge3", "task-resolved", "att-1")
		if _, err := store.RecordUncertainOp("proj-edge3", "task-resolved", "att-1", state.UncertainOperation{
			ID:      "op-resolved-1",
			Kind:    "write_file",
			Intent:  "write patch",
			Outcome: state.OutcomeUnknown,
		}, "worker-1"); err != nil {
			t.Fatalf("RecordUncertainOp error: %v", err)
		}
		if _, err := store.ResolveUncertainOp("proj-edge3", "task-resolved", "att-1", "op-resolved-1", state.OutcomeConfirmedApplied, "confirmed on disk", "human"); err != nil {
			t.Fatalf("ResolveUncertainOp error: %v", err)
		}
		if _, err := cpStore.SaveCheckpoint(Checkpoint{
			ProjectID:       "proj-edge3",
			TaskID:          "task-resolved",
			AttemptID:       "att-1",
			Step:            2,
			Owner:           "worker-1",
			LastHeartbeatAt: clk.Now(),
			SavedAt:         clk.Now(),
			PendingOpID:     "op-resolved-1",
		}); err != nil {
			t.Fatalf("SaveCheckpoint error: %v", err)
		}
		clk.Advance(time.Minute)

		out, err := rec.ReconcileTask(context.Background(), "proj-edge3", "task-resolved", 30*time.Second)
		if err != nil {
			t.Fatalf("ReconcileTask error: %v", err)
		}
		if out.Action != ActionSafeResume {
			t.Fatalf("expected ActionSafeResume when checkpoint PendingOpID is already resolved, got %+v", out)
		}

		// VerifyBeforeResume on queued (ActionNoop) returns ErrResumeBlocked.
		if _, err := store.CreateTask(state.Task{ID: "task-q", ProjectID: "proj-edge3", Title: "Q"}, "human"); err != nil {
			t.Fatalf("CreateTask error: %v", err)
		}
		if _, _, err := rec.VerifyBeforeResume(context.Background(), "proj-edge3", "task-q", "worker-2", 30*time.Second); !errors.Is(err, ErrResumeBlocked) {
			t.Fatalf("expected ErrResumeBlocked for queued task, got %v", err)
		}

		// Task already in ExecutionUnknown stays unknown and escalates.
		seedRunningTask(t, store, "proj-edge3", "task-unk", "att-u")
		if _, err := store.TransitionExecution("proj-edge3", "task-unk", state.ExecutionUnknown, "unknown", "worker-1"); err != nil {
			t.Fatalf("TransitionExecution unknown error: %v", err)
		}
		unkOut, err := rec.ReconcileTask(context.Background(), "proj-edge3", "task-unk", 30*time.Second)
		if err != nil {
			t.Fatalf("ReconcileTask unknown error: %v", err)
		}
		if unkOut.Action != ActionEscalateHuman || unkOut.NewStatus != state.ExecutionUnknown {
			t.Fatalf("expected ExecutionUnknown + ActionEscalateHuman, got %+v", unkOut)
		}
	})
}

func TestReconcileCompletedTaskWithUnresolvedUncertainOpEscalates(t *testing.T) {
	root := t.TempDir()
	clk := newManualClock(time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC))
	store, err := state.NewFileStore(root, state.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore error: %v", err)
	}
	cpStore, err := NewCheckpointStore(root, WithCheckpointClock(clk.Now))
	if err != nil {
		t.Fatalf("NewCheckpointStore error: %v", err)
	}
	rec, err := NewReconciler(store, cpStore, &fakeSandboxRunner{}, newFakeProcessInspector(), clk.Now)
	if err != nil {
		t.Fatalf("NewReconciler error: %v", err)
	}

	seedRunningTask(t, store, "proj-pub", "task-completed-uncertain", "att-1")
	if _, err := store.TransitionExecution("proj-pub", "task-completed-uncertain", state.ExecutionCompleted, "worker finished cleanly", "worker-1"); err != nil {
		t.Fatalf("TransitionExecution completed error: %v", err)
	}
	// Simulate post-completion GitHub publish recording an uncertain op that timed out ambiguously.
	if _, err := store.RecordUncertainOp("proj-pub", "task-completed-uncertain", "att-1", state.UncertainOperation{
		ID:      "publish-pr-1",
		Kind:    "publish_pr",
		Intent:  "push branch and open PR",
		Outcome: state.OutcomeUnknown,
	}, "publisher"); err != nil {
		t.Fatalf("RecordUncertainOp error: %v", err)
	}

	out, err := rec.ReconcileTask(context.Background(), "proj-pub", "task-completed-uncertain", 30*time.Second)
	if err != nil {
		t.Fatalf("ReconcileTask error: %v", err)
	}
	if out.Action != ActionEscalateHuman {
		t.Fatalf("expected ActionEscalateHuman for completed task with unresolved publish op, got %s (%s)", out.Action, out.Reason)
	}
	if len(out.UnresolvedUncertainOps) != 1 || out.UnresolvedUncertainOps[0] != "publish-pr-1" {
		t.Fatalf("expected UnresolvedUncertainOps [publish-pr-1], got %v", out.UnresolvedUncertainOps)
	}

	if _, _, err := rec.VerifyBeforeResume(context.Background(), "proj-pub", "task-completed-uncertain", "worker-2", 30*time.Second); !errors.Is(err, ErrHumanEscalationRequired) {
		t.Fatalf("VerifyBeforeResume expected ErrHumanEscalationRequired, got %v", err)
	}
}
