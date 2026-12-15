package control

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
)

type mockSandboxRunner struct {
	mu          sync.Mutex
	stopCalls   int
	stopErr     error
	stopHook    func(ctx context.Context) error
	otherCalls  []string
}

func (m *mockSandboxRunner) PrepareTask(_ context.Context, _ sandbox.TaskPrepareRequest) (sandbox.PreparedTask, error) {
	m.mu.Lock()
	m.otherCalls = append(m.otherCalls, "PrepareTask")
	m.mu.Unlock()
	return sandbox.PreparedTask{}, nil
}

func (m *mockSandboxRunner) Exec(_ context.Context, _ sandbox.ExecRequest) (sandbox.ExecResult, error) {
	m.mu.Lock()
	m.otherCalls = append(m.otherCalls, "Exec")
	m.mu.Unlock()
	return sandbox.ExecResult{}, nil
}

func (m *mockSandboxRunner) Stop(ctx context.Context) error {
	m.mu.Lock()
	m.stopCalls++
	hook := m.stopHook
	err := m.stopErr
	m.mu.Unlock()
	if hook != nil {
		return hook(ctx)
	}
	return err
}

func (m *mockSandboxRunner) Cleanup(_ context.Context, _ string) error {
	m.mu.Lock()
	m.otherCalls = append(m.otherCalls, "Cleanup")
	m.mu.Unlock()
	return nil
}

func (m *mockSandboxRunner) StopCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopCalls
}

type mockProcessTreeController struct {
	mu      sync.Mutex
	pids    []int
	report  KillReport
	err     error
	killFn  func(ctx context.Context, rootPID int) (KillReport, error)
}

func (m *mockProcessTreeController) KillProcessTree(ctx context.Context, rootPID int) (KillReport, error) {
	m.mu.Lock()
	m.pids = append(m.pids, rootPID)
	fn := m.killFn
	rep := m.report
	err := m.err
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, rootPID)
	}
	if rep.RootPID == 0 {
		rep.RootPID = rootPID
	}
	return rep, err
}

func (m *mockProcessTreeController) KilledPIDs() []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]int, len(m.pids))
	copy(out, m.pids)
	return out
}

func setupRunningTaskFixture(t *testing.T) (*state.FileStore, string, string, state.ProjectID, state.TaskID, state.AttemptID) {
	t.Helper()

	baseDir := t.TempDir()
	stateDir := filepath.Join(baseDir, "state")
	latchDir := filepath.Join(baseDir, "latches")

	store, err := state.NewFileStore(stateDir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	proj := state.ProjectID("proj-stop")
	taskID := state.TaskID("task-stop-001")
	attID := state.AttemptID("attempt-1")

	if _, err := store.CreateTask(state.Task{
		ID:        taskID,
		ProjectID: proj,
		Title:     "Run bounded coding task",
	}, "human-alice"); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := store.TransitionExecution(proj, taskID, state.ExecutionPlanning, "planning", "worker"); err != nil {
		t.Fatalf("TransitionExecution planning: %v", err)
	}
	plan1, err := store.RecordPlan(proj, taskID, state.PlanRevision{
		Version:     1,
		Summary:     "Plan v1",
		ContentHash: state.ComputeSHA256([]byte("Plan v1")),
	}, "worker")
	if err != nil {
		t.Fatalf("RecordPlan: %v", err)
	}
	if _, err := store.TransitionExecution(proj, taskID, state.ExecutionAwaitingPlanApproval, "awaiting approval", "worker"); err != nil {
		t.Fatalf("TransitionExecution awaiting: %v", err)
	}
	if _, err := store.RecordApproval(proj, taskID, state.Approval{
		ID:          "app-plan-1",
		Scope:       state.ApprovalScopePlan,
		Approver:    "human-alice",
		ActorType:   state.ActorHuman,
		PlanVersion: plan1.Version,
		PlanHash:    plan1.ContentHash,
		Decision:    state.DecisionApproved,
	}); err != nil {
		t.Fatalf("RecordApproval: %v", err)
	}
	if _, err := store.StartAttempt(proj, taskID, state.StartAttemptInput{
		AttemptID: attID,
		Actor:     "worker",
		BaseSHA:   "1111111111111111111111111111111111111111",
		DiffSHA:   "2222222222222222222222222222222222222222",
		HeadSHA:   "3333333333333333333333333333333333333333",
	}); err != nil {
		t.Fatalf("StartAttempt: %v", err)
	}

	return store, stateDir, latchDir, proj, taskID, attID
}

func spawnProcessGroupHelper(t *testing.T, name string, args ...string) (*exec.Cmd, <-chan struct{}) {
	t.Helper()

	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s %v: %v", name, args, err)
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	t.Cleanup(func() {
		select {
		case <-done:
			return
		default:
		}
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})

	return cmd, done
}

func TestStopTaskCancelsBlockedHangingModelLocallyInMilliseconds(t *testing.T) {
	store, stateDir, latchDir, proj, taskID, attID := setupRunningTaskFixture(t)
	sb := &mockSandboxRunner{}

	sc, err := NewStopController(StopControllerConfig{
		Store:    store,
		LatchDir: latchDir,
		Sandbox:  sb,
	})
	if err != nil {
		t.Fatalf("NewStopController: %v", err)
	}

	// Simulate a completely hanging/unreachable model API call that blocks until canceled.
	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	if err := sc.RegisterActiveRun(proj, taskID, attID, 0, cancelRun); err != nil {
		t.Fatalf("RegisterActiveRun: %v", err)
	}

	modelEntered := make(chan struct{})
	modelExited := make(chan error, 1)
	go func() {
		close(modelEntered)
		<-runCtx.Done()
		modelExited <- runCtx.Err()
	}()
	<-modelEntered

	// GuardStep succeeds before stop.
	if err := sc.GuardStep(proj, taskID); err != nil {
		t.Fatalf("GuardStep before stop should succeed, got %v", err)
	}

	start := time.Now()
	report, err := sc.StopTask(context.Background(), StopRequest{
		ProjectID: proj,
		TaskID:    taskID,
		AttemptID: attID,
		Actor:     "human-alice",
		Reason:    "model API hanging, local emergency stop",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("StopTask failed: %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("expected StopTask to complete in milliseconds locally, took %s", elapsed)
	}

	select {
	case mErr := <-modelExited:
		if !errors.Is(mErr, context.Canceled) {
			t.Fatalf("expected hanging model call to exit with context.Canceled, got %v", mErr)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("hanging model goroutine did not terminate after StopTask")
	}

	if !report.StopLatchPersisted {
		t.Fatalf("expected StopLatchPersisted == true")
	}
	if !report.CancelInvoked {
		t.Fatalf("expected CancelInvoked == true")
	}
	if !report.SandboxStopped || sb.StopCalls() != 1 {
		t.Fatalf("expected SandboxStopped == true and 1 stop call, got stopped=%v calls=%d", report.SandboxStopped, sb.StopCalls())
	}
	if !report.ConfirmedStopped {
		t.Fatalf("expected ConfirmedStopped == true")
	}
	if report.ExternalReverted {
		t.Fatalf("expected ExternalReverted == false")
	}
	if report.ExecutionStatus != state.ExecutionStopped {
		t.Fatalf("expected ExecutionStatus stopped, got %q", report.ExecutionStatus)
	}

	// Verify durable state transitioned to stopped and recorded both stop_requested & task_stopped events.
	task, err := store.GetTask(proj, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.ExecutionStatus != state.ExecutionStopped {
		t.Fatalf("expected durable task status stopped, got %q", task.ExecutionStatus)
	}

	events, err := store.ListEvents(proj)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var sawRequested, sawStopped bool
	for _, ev := range events {
		if ev.TaskID != taskID {
			continue
		}
		if ev.Type == "stop_requested" {
			sawRequested = true
		}
		if ev.Type == "task_stopped" {
			sawStopped = true
		}
	}
	if !sawRequested || !sawStopped {
		t.Fatalf("expected both stop_requested (%v) and task_stopped (%v) audit events", sawRequested, sawStopped)
	}

	// GuardStep MUST reject any subsequent step/command immediately.
	if err := sc.GuardStep(proj, taskID); !errors.Is(err, ErrTaskStopped) {
		t.Fatalf("expected GuardStep to return ErrTaskStopped, got %v", err)
	}

	// RegisterActiveRun after stop MUST reject with ErrTaskStopped and cancel the passed cancelFn.
	var lateCanceled atomic.Bool
	if err := sc.RegisterActiveRun(proj, taskID, "att-2", 0, func() { lateCanceled.Store(true) }); !errors.Is(err, ErrTaskStopped) {
		t.Fatalf("expected RegisterActiveRun after stop to return ErrTaskStopped, got %v", err)
	}
	if !lateCanceled.Load() {
		t.Fatalf("expected RegisterActiveRun to invoke cancelFn immediately when task is already stopped")
	}

	// Simulate full process restart: brand new FileStore + StopController pointing at same LatchDir.
	reopenedStore, err := state.NewFileStore(stateDir)
	if err != nil {
		t.Fatalf("reopen FileStore: %v", err)
	}
	reopenedSC, err := NewStopController(StopControllerConfig{
		Store:    reopenedStore,
		LatchDir: latchDir,
		Sandbox:  sb,
	})
	if err != nil {
		t.Fatalf("reopen StopController: %v", err)
	}
	if err := reopenedSC.GuardStep(proj, taskID); !errors.Is(err, ErrTaskStopped) {
		t.Fatalf("expected GuardStep after restart to return ErrTaskStopped, got %v", err)
	}
}

func TestOSProcessTreeControllerKillsRealChildProcessGroup(t *testing.T) {
	t.Run("clean_sigterm", func(t *testing.T) {
		cmd, waitCh := spawnProcessGroupHelper(t, "/bin/sleep", "30")
		ctrl := NewOSProcessTreeController(
			WithGracePeriod(200*time.Millisecond),
			WithPollInterval(10*time.Millisecond),
		)

		report, err := ctrl.KillProcessTree(context.Background(), cmd.Process.Pid)
		if err != nil {
			t.Fatalf("KillProcessTree failed: %v (report=%+v)", err, report)
		}
		if !report.TermSent {
			t.Fatalf("expected TermSent == true")
		}
		if !report.ConfirmedDead {
			t.Fatalf("expected ConfirmedDead == true")
		}
		if report.AlreadyExited {
			t.Fatalf("expected AlreadyExited == false")
		}

		select {
		case <-waitCh:
		case <-time.After(1 * time.Second):
			t.Fatalf("child process did not exit after KillProcessTree")
		}
	})

	t.Run("escalates_sigterm_to_sigkill", func(t *testing.T) {
		// Child ignores SIGTERM so OSProcessTreeController must escalate to SIGKILL.
		cmd, waitCh := spawnProcessGroupHelper(t, "/bin/sh", "-c", `trap "" TERM; exec /bin/sleep 30`)
		// Give shell a tiny moment to install the TERM trap.
		time.Sleep(40 * time.Millisecond)

		ctrl := NewOSProcessTreeController(
			WithGracePeriod(60*time.Millisecond),
			WithPollInterval(10*time.Millisecond),
			WithKillTimeout(1*time.Second),
		)

		report, err := ctrl.KillProcessTree(context.Background(), cmd.Process.Pid)
		if err != nil {
			t.Fatalf("KillProcessTree escalation failed: %v (report=%+v)", err, report)
		}
		if !report.TermSent || !report.KillSent || !report.ConfirmedDead {
			t.Fatalf("expected TermSent=true, KillSent=true, ConfirmedDead=true; got %+v", report)
		}

		select {
		case <-waitCh:
		case <-time.After(1 * time.Second):
			t.Fatalf("SIGTERM-ignoring child did not exit after SIGKILL escalation")
		}
	})

	t.Run("already_exited_pid", func(t *testing.T) {
		cmd, waitCh := spawnProcessGroupHelper(t, "/bin/sh", "-c", "exit 0")
		<-waitCh

		ctrl := NewOSProcessTreeController()
		report, err := ctrl.KillProcessTree(context.Background(), cmd.Process.Pid)
		if err != nil {
			t.Fatalf("expected nil error for already exited PID, got %v", err)
		}
		if !report.AlreadyExited || !report.ConfirmedDead {
			t.Fatalf("expected AlreadyExited=true and ConfirmedDead=true, got %+v", report)
		}
	})

	t.Run("safety_guards", func(t *testing.T) {
		ctrl := NewOSProcessTreeController()
		for _, badPID := range []int{-5, 0, 1, os.Getpid()} {
			if _, err := ctrl.KillProcessTree(context.Background(), badPID); err == nil {
				t.Fatalf("expected safety error for pid %d", badPID)
			}
		}
	})
}

func TestStopTaskTerminatesRealChildProcessTreeAndStopsSandbox(t *testing.T) {
	store, _, latchDir, proj, taskID, attID := setupRunningTaskFixture(t)
	sb := &mockSandboxRunner{}

	sc, err := NewStopController(StopControllerConfig{
		Store:       store,
		LatchDir:    latchDir,
		Sandbox:     sb,
		ProcessTree: NewOSProcessTreeController(WithGracePeriod(100*time.Millisecond), WithPollInterval(10*time.Millisecond)),
	})
	if err != nil {
		t.Fatalf("NewStopController: %v", err)
	}

	cmd, waitCh := spawnProcessGroupHelper(t, "/bin/sh", "-c", "/bin/sleep 30 & /bin/sleep 30 & wait")
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := sc.RegisterActiveRun(proj, taskID, attID, cmd.Process.Pid, cancel); err != nil {
		t.Fatalf("RegisterActiveRun: %v", err)
	}

	report, err := sc.StopTask(context.Background(), StopRequest{
		ProjectID: proj,
		TaskID:    taskID,
		Actor:     "human-alice",
		Reason:    "terminate process tree",
	})
	if err != nil {
		t.Fatalf("StopTask failed: %v", err)
	}
	if report.ProcessKillReport == nil || !report.ProcessKillReport.ConfirmedDead {
		t.Fatalf("expected confirmed dead process kill report, got %+v", report.ProcessKillReport)
	}
	if !report.ConfirmedStopped || !report.SandboxStopped || report.ExternalReverted {
		t.Fatalf("unexpected stop report: %+v", report)
	}

	select {
	case <-waitCh:
	case <-time.After(1 * time.Second):
		t.Fatalf("process group leader did not exit after StopTask")
	}

	if err := sc.GuardStep(proj, taskID); !errors.Is(err, ErrTaskStopped) {
		t.Fatalf("expected GuardStep to return ErrTaskStopped, got %v", err)
	}
}

func TestStopTaskExplicitFailureWhenProcessRefusesToDie(t *testing.T) {
	store, _, latchDir, proj, taskID, attID := setupRunningTaskFixture(t)
	sb := &mockSandboxRunner{}
	pt := &mockProcessTreeController{
		report: KillReport{
			RootPID:        424242,
			PGID:           424242,
			TermSent:       true,
			KillSent:       true,
			ConfirmedDead:  false,
			FailureDetails: "EPERM: child refused termination",
		},
		err: errors.New("EPERM: operation not permitted"),
	}

	sc, err := NewStopController(StopControllerConfig{
		Store:       store,
		LatchDir:    latchDir,
		Sandbox:     sb,
		ProcessTree: pt,
	})
	if err != nil {
		t.Fatalf("NewStopController: %v", err)
	}

	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sc.RegisterActiveRun(proj, taskID, attID, 424242, cancel); err != nil {
		t.Fatalf("RegisterActiveRun: %v", err)
	}

	report, err := sc.StopTask(context.Background(), StopRequest{
		ProjectID: proj,
		TaskID:    taskID,
		AttemptID: attID,
		Actor:     "human-alice",
		Reason:    "stop stubborn child",
	})
	if !errors.Is(err, ErrStopFailed) {
		t.Fatalf("expected ErrStopFailed, got %v", err)
	}
	if report.ConfirmedStopped {
		t.Fatalf("expected ConfirmedStopped == false on process kill failure")
	}
	if report.ExternalReverted {
		t.Fatalf("expected ExternalReverted == false")
	}
	if !strings.Contains(report.ExplicitFailure, "EPERM") {
		t.Fatalf("expected ExplicitFailure to mention process failure, got %q", report.ExplicitFailure)
	}
	if sb.StopCalls() != 1 {
		t.Fatalf("expected sandbox.Stop to still be attempted even when process kill failed, got %d calls", sb.StopCalls())
	}

	// Task MUST transition to unknown (NEVER silently pretend stopped).
	task, err := store.GetTask(proj, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.ExecutionStatus != state.ExecutionUnknown {
		t.Fatalf("expected durable task status unknown on stop failure, got %q", task.ExecutionStatus)
	}
	if report.ExecutionStatus != state.ExecutionUnknown {
		t.Fatalf("expected report.ExecutionStatus unknown, got %q", report.ExecutionStatus)
	}

	// Audit log must record stop_failed and NOT task_stopped.
	events, err := store.ListEvents(proj)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var sawFailed, sawStopped bool
	for _, ev := range events {
		if ev.TaskID != taskID {
			continue
		}
		if ev.Type == "stop_failed" {
			sawFailed = true
		}
		if ev.Type == "task_stopped" {
			sawStopped = true
		}
	}
	if !sawFailed || sawStopped {
		t.Fatalf("expected stop_failed=true and task_stopped=false, got failed=%v stopped=%v", sawFailed, sawStopped)
	}

	// Durable stop latch must STILL block future steps fail-closed!
	if err := sc.GuardStep(proj, taskID); !errors.Is(err, ErrTaskStopped) {
		t.Fatalf("expected GuardStep to still fail closed with ErrTaskStopped, got %v", err)
	}
}

func TestStopTaskExplicitFailureWhenSandboxStopFails(t *testing.T) {
	store, _, latchDir, proj, taskID, attID := setupRunningTaskFixture(t)
	sb := &mockSandboxRunner{
		stopErr: errors.New("lima stop timed out"),
	}
	pt := &mockProcessTreeController{
		report: KillReport{
			RootPID:       9876,
			ConfirmedDead: true,
			TermSent:      true,
		},
	}

	sc, err := NewStopController(StopControllerConfig{
		Store:       store,
		LatchDir:    latchDir,
		Sandbox:     sb,
		ProcessTree: pt,
	})
	if err != nil {
		t.Fatalf("NewStopController: %v", err)
	}

	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sc.RegisterActiveRun(proj, taskID, attID, 9876, cancel); err != nil {
		t.Fatalf("RegisterActiveRun: %v", err)
	}

	report, err := sc.StopTask(context.Background(), StopRequest{
		ProjectID: proj,
		TaskID:    taskID,
		AttemptID: attID,
		Actor:     "human-alice",
		Reason:    "stop sandbox",
	})
	if !errors.Is(err, ErrStopFailed) {
		t.Fatalf("expected ErrStopFailed when sandbox.Stop fails, got %v", err)
	}
	if report.ConfirmedStopped {
		t.Fatalf("expected ConfirmedStopped == false")
	}
	if report.SandboxStopped {
		t.Fatalf("expected SandboxStopped == false")
	}
	if !strings.Contains(report.ExplicitFailure, "lima stop timed out") {
		t.Fatalf("expected ExplicitFailure to contain sandbox error, got %q", report.ExplicitFailure)
	}

	task, err := store.GetTask(proj, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.ExecutionStatus != state.ExecutionUnknown {
		t.Fatalf("expected durable status unknown, got %q", task.ExecutionStatus)
	}

	// GuardStep must still block any further commands.
	if err := sc.GuardStep(proj, taskID); !errors.Is(err, ErrTaskStopped) {
		t.Fatalf("expected GuardStep to return ErrTaskStopped, got %v", err)
	}
}

func TestStopTaskSurfacesAndRecordsInFlightUncertainOperations(t *testing.T) {
	store, _, latchDir, proj, taskID, attID := setupRunningTaskFixture(t)
	sb := &mockSandboxRunner{}

	// Record one resolved op (should NOT appear in PotentiallyCompletedOps)
	// and one unresolved in-flight op (MUST appear).
	if _, err := store.RecordUncertainOp(proj, taskID, attID, state.UncertainOperation{
		ID:      "op-resolved-1",
		Kind:    "write_file",
		Intent:  "write_file path=README.md",
		Outcome: state.OutcomeUnknown,
	}, "worker"); err != nil {
		t.Fatalf("RecordUncertainOp resolved: %v", err)
	}
	if _, err := store.ResolveUncertainOp(proj, taskID, attID, "op-resolved-1", state.OutcomeConfirmedApplied, "applied", "worker"); err != nil {
		t.Fatalf("ResolveUncertainOp: %v", err)
	}
	if _, err := store.RecordUncertainOp(proj, taskID, attID, state.UncertainOperation{
		ID:      "op-inflight-1",
		Kind:    "run_command",
		Intent:  "npm test",
		Outcome: state.OutcomeUnknown,
	}, "worker"); err != nil {
		t.Fatalf("RecordUncertainOp inflight: %v", err)
	}

	sc, err := NewStopController(StopControllerConfig{
		Store:    store,
		LatchDir: latchDir,
		Sandbox:  sb,
	})
	if err != nil {
		t.Fatalf("NewStopController: %v", err)
	}

	report, err := sc.StopTask(context.Background(), StopRequest{
		ProjectID: proj,
		TaskID:    taskID,
		AttemptID: attID,
		Actor:     "human-alice",
		Reason:    "stop mid-operation",
		InFlightOp: &state.UncertainOperation{
			ID:      "op-inflight-2",
			Kind:    "write_file",
			Intent:  "write_file path=src/ledger.ts",
			Outcome: state.OutcomeUnknown,
		},
	})
	if err != nil {
		t.Fatalf("StopTask: %v", err)
	}

	if len(report.PotentiallyCompletedOps) != 2 {
		t.Fatalf("expected 2 PotentiallyCompletedOps, got %d: %+v", len(report.PotentiallyCompletedOps), report.PotentiallyCompletedOps)
	}
	found := map[string]bool{}
	for _, op := range report.PotentiallyCompletedOps {
		found[op.ID] = true
		if op.Outcome != state.OutcomeUnknown {
			t.Fatalf("expected uncertain op %q to have OutcomeUnknown, got %q", op.ID, op.Outcome)
		}
	}
	if !found["op-inflight-1"] || !found["op-inflight-2"] {
		t.Fatalf("missing expected uncertain ops in report: %+v", report.PotentiallyCompletedOps)
	}
	if found["op-resolved-1"] {
		t.Fatalf("resolved op must not appear in PotentiallyCompletedOps")
	}

	// Verify both uncertain ops are durably stored on the attempt.
	task, err := store.GetTask(proj, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if !task.Attempts[0].HasUnresolvedUncertainOps() {
		t.Fatalf("expected durable attempt to retain unresolved uncertain ops")
	}
}

func TestStopTaskNeverRevertsExternalCommitsOrPRArtifacts(t *testing.T) {
	store, _, latchDir, proj, taskID, attID := setupRunningTaskFixture(t)
	sb := &mockSandboxRunner{}

	// Attach a published PR artifact and pending CI status to represent external state.
	if _, err := store.UpdateCIStatus(proj, taskID, state.CIPending, "publisher"); err != nil {
		t.Fatalf("UpdateCIStatus: %v", err)
	}
	prArtifact := state.Artifact{
		ID:        "pr-101",
		Kind:      "pr_publication",
		Path:      "artifacts/pr-101.json",
		SHA256:    state.ComputeSHA256([]byte(`{"pr_number":101,"url":"https://github.com/org/repo/pull/101"}`)),
		SizeBytes: 64,
		Redacted:  true,
	}
	if _, err := store.AttachArtifact(proj, taskID, prArtifact, "publisher"); err != nil {
		t.Fatalf("AttachArtifact: %v", err)
	}

	beforeTask, err := store.GetTask(proj, taskID)
	if err != nil {
		t.Fatalf("GetTask before: %v", err)
	}

	sc, err := NewStopController(StopControllerConfig{
		Store:    store,
		LatchDir: latchDir,
		Sandbox:  sb,
	})
	if err != nil {
		t.Fatalf("NewStopController: %v", err)
	}

	report, err := sc.StopTask(context.Background(), StopRequest{
		ProjectID: proj,
		TaskID:    taskID,
		AttemptID: attID,
		Actor:     "human-alice",
		Reason:    "cancel local work after PR created",
	})
	if err != nil {
		t.Fatalf("StopTask: %v", err)
	}

	if report.ExternalReverted {
		t.Fatalf("cancellation MUST NEVER revert external commits or PRs (ExternalReverted must be false)")
	}
	if !report.ConfirmedStopped {
		t.Fatalf("expected ConfirmedStopped == true")
	}

	afterTask, err := store.GetTask(proj, taskID)
	if err != nil {
		t.Fatalf("GetTask after: %v", err)
	}
	if afterTask.BaseSHA != beforeTask.BaseSHA || afterTask.DiffSHA != beforeTask.DiffSHA || afterTask.HeadSHA != beforeTask.HeadSHA {
		t.Fatalf("external commit SHAs were unexpectedly mutated: before=(%s,%s,%s) after=(%s,%s,%s)",
			beforeTask.BaseSHA, beforeTask.DiffSHA, beforeTask.HeadSHA,
			afterTask.BaseSHA, afterTask.DiffSHA, afterTask.HeadSHA)
	}
	if afterTask.CIStatus != state.CIPending {
		t.Fatalf("expected CIStatus to remain pending (untouched), got %q", afterTask.CIStatus)
	}
	if len(afterTask.Artifacts) != 1 || afterTask.Artifacts[0].ID != prArtifact.ID {
		t.Fatalf("expected PR artifact to remain untouched, got %+v", afterTask.Artifacts)
	}
}

func TestStopControllerGuardStepConcurrentAndWithoutLatchDir(t *testing.T) {
	store, stateDir, _, proj, taskID, attID := setupRunningTaskFixture(t)
	sb := &mockSandboxRunner{}

	// No LatchDir configured -> durability still works via FileStore status & events.jsonl.
	sc, err := NewStopController(StopControllerConfig{
		Store:   store,
		Sandbox: sb,
	})
	if err != nil {
		t.Fatalf("NewStopController: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sc.RegisterActiveRun(proj, taskID, attID, 0, cancel); err != nil {
		t.Fatalf("RegisterActiveRun: %v", err)
	}

	var wg sync.WaitGroup
	stopIssued := make(chan struct{})
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				err := sc.GuardStep(proj, taskID)
				if errors.Is(err, ErrTaskStopped) {
					return
				}
				select {
				case <-stopIssued:
				case <-time.After(2 * time.Millisecond):
				}
			}
		}()
	}

	if _, err := sc.StopTask(context.Background(), StopRequest{
		ProjectID: proj,
		TaskID:    taskID,
		Actor:     "human-alice",
		Reason:    "concurrent stop test",
	}); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	close(stopIssued)
	wg.Wait()
	<-runCtx.Done()

	// Fresh controller without LatchDir after restart still fails closed.
	reopenedStore, err := state.NewFileStore(stateDir)
	if err != nil {
		t.Fatalf("reopen FileStore: %v", err)
	}
	reopenedSC, err := NewStopController(StopControllerConfig{
		Store:   reopenedStore,
		Sandbox: sb,
	})
	if err != nil {
		t.Fatalf("reopen StopController: %v", err)
	}
	if err := reopenedSC.GuardStep(proj, taskID); !errors.Is(err, ErrTaskStopped) {
		t.Fatalf("expected GuardStep without LatchDir after restart to return ErrTaskStopped, got %v", err)
	}
}

func TestStopControllerRejectsCompletedTaskAndInvalidConfig(t *testing.T) {
	if _, err := NewStopController(StopControllerConfig{}); err == nil {
		t.Fatalf("expected error when Store is nil")
	}

	store, _, latchDir, proj, taskID, _ := setupRunningTaskFixture(t)
	if _, err := store.TransitionExecution(proj, taskID, state.ExecutionCompleted, "finished", "worker"); err != nil {
		t.Fatalf("TransitionExecution completed: %v", err)
	}

	sc, err := NewStopController(StopControllerConfig{
		Store:    store,
		LatchDir: latchDir,
		Sandbox:  &mockSandboxRunner{},
	})
	if err != nil {
		t.Fatalf("NewStopController: %v", err)
	}

	if _, err := sc.StopTask(context.Background(), StopRequest{
		ProjectID: proj,
		TaskID:    taskID,
		Actor:     "human-alice",
	}); !errors.Is(err, ErrInvalidTaskState) {
		t.Fatalf("expected ErrInvalidTaskState for completed task, got %v", err)
	}
}

func TestStopControllerUpdatePIDUnregisterAndDuplicateInFlightOp(t *testing.T) {
	store, _, latchDir, proj, taskID, attID := setupRunningTaskFixture(t)
	sb := &mockSandboxRunner{}
	pt := &mockProcessTreeController{
		report: KillReport{
			ConfirmedDead: true,
			TermSent:      true,
		},
	}

	sc, err := NewStopController(StopControllerConfig{
		Store:       store,
		LatchDir:    latchDir,
		Sandbox:     sb,
		ProcessTree: pt,
		StopTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewStopController: %v", err)
	}

	// Register, update PID, unregister, then re-register to verify lifecycle.
	_, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	if err := sc.RegisterActiveRun(proj, taskID, attID, 0, cancel1); err != nil {
		t.Fatalf("RegisterActiveRun 1: %v", err)
	}
	if err := sc.UpdateActivePID(proj, taskID, 7777); err != nil {
		t.Fatalf("UpdateActivePID: %v", err)
	}
	sc.UnregisterActiveRun(proj, taskID)

	_, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	if err := sc.RegisterActiveRun(proj, taskID, attID, 0, cancel2); err != nil {
		t.Fatalf("RegisterActiveRun 2: %v", err)
	}
	if err := sc.UpdateActivePID(proj, taskID, 8888); err != nil {
		t.Fatalf("UpdateActivePID 2: %v", err)
	}

	// Pre-record an uncertain op and pass the same op ID in StopRequest.InFlightOp to verify idempotency.
	op := state.UncertainOperation{
		ID:      "op-dup-1",
		Kind:    "run_command",
		Intent:  "go test ./...",
		Outcome: state.OutcomeUnknown,
	}
	if _, err := store.RecordUncertainOp(proj, taskID, attID, op, "worker"); err != nil {
		t.Fatalf("RecordUncertainOp: %v", err)
	}

	report, err := sc.StopTask(context.Background(), StopRequest{
		ProjectID:  proj,
		TaskID:     taskID,
		InFlightOp: &op,
	})
	if err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	if !report.ConfirmedStopped {
		t.Fatalf("expected ConfirmedStopped == true")
	}
	killed := pt.KilledPIDs()
	if len(killed) != 1 || killed[0] != 8888 {
		t.Fatalf("expected updated PID 8888 to be killed, got %v", killed)
	}
	if len(report.PotentiallyCompletedOps) != 1 || report.PotentiallyCompletedOps[0].ID != "op-dup-1" {
		t.Fatalf("expected op-dup-1 in PotentiallyCompletedOps, got %+v", report.PotentiallyCompletedOps)
	}

	// UpdateActivePID after stop must return ErrTaskStopped.
	if err := sc.UpdateActivePID(proj, taskID, 9999); !errors.Is(err, ErrTaskStopped) {
		t.Fatalf("expected UpdateActivePID after stop to return ErrTaskStopped, got %v", err)
	}

	// Wiring FeedbackController with StopController.GuardStep blocks feedback on stopped tasks.
	fc, err := NewFeedbackController(store, WithStopGuard(sc.GuardStep))
	if err != nil {
		t.Fatalf("NewFeedbackController: %v", err)
	}
	if _, err := fc.SubmitFeedback(proj, taskID, FeedbackRequest{
		Actor:     "human-alice",
		ActorType: state.ActorHuman,
		Comment:   "cannot revise stopped task",
	}); !errors.Is(err, ErrTaskStopped) {
		t.Fatalf("expected ErrTaskStopped from FeedbackController wired to StopController.GuardStep, got %v", err)
	}
}

func TestOSProcessTreeControllerRefusesSameProcessGroup(t *testing.T) {
	// Spawn a child WITHOUT Setpgid so it shares the test runner's own process group.
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})

	ctrl := NewOSProcessTreeController()
	rep, err := ctrl.KillProcessTree(context.Background(), cmd.Process.Pid)
	if !errors.Is(err, ErrStopFailed) {
		t.Fatalf("expected ErrStopFailed when child shares caller process group, got %v", err)
	}
	if rep.ConfirmedDead || rep.TermSent || rep.KillSent {
		t.Fatalf("must not signal caller process group, got report=%+v", rep)
	}
}
