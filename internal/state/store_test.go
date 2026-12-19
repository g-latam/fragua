package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFileStore_FullLifecycleAndRestartDurability(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))

	store, err := NewFileStore(dir, WithClock(clk.Now), WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	created, err := store.CreateTask(Task{
		ID:          "SMA-163",
		ProjectID:   "fragua",
		Title:       "Durable state and leases",
		Description: "Local source of truth",
		BaseSHA:     "base000",
	}, "seto")
	if err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	if created.ExecutionStatus != ExecutionQueued || created.CIStatus != CINotRun || created.AcceptanceStatus != AcceptancePending {
		t.Fatalf("unexpected initial statuses: exec=%q ci=%q acc=%q", created.ExecutionStatus, created.CIStatus, created.AcceptanceStatus)
	}

	// Cannot jump from queued -> running or planning -> running.
	if _, err := store.StartAttempt("fragua", "SMA-163", StartAttemptInput{AttemptID: "att-0", Actor: "worker-1"}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("StartAttempt from queued err = %v, want ErrInvalidTransition", err)
	}

	// Move queued -> planning -> record plan -> awaiting_plan_approval.
	clk.Advance(time.Minute)
	if _, err := store.TransitionExecution("fragua", "SMA-163", ExecutionPlanning, "start planning", "orchestrator"); err != nil {
		t.Fatalf("TransitionExecution queued->planning failed: %v", err)
	}
	planHashV1 := ComputeSHA256([]byte("plan v1: types + lease + store"))
	plan1, err := store.RecordPlan("fragua", "SMA-163", PlanRevision{
		Summary:     "plan v1: types + lease + store",
		ContentHash: planHashV1,
	}, "planner")
	if err != nil {
		t.Fatalf("RecordPlan v1 failed: %v", err)
	}
	if plan1.Version != 1 {
		t.Fatalf("plan1.Version = %d, want 1", plan1.Version)
	}

	if _, err := store.TransitionExecution("fragua", "SMA-163", ExecutionAwaitingPlanApproval, "plan ready", "orchestrator"); err != nil {
		t.Fatalf("TransitionExecution planning->awaiting_plan_approval failed: %v", err)
	}

	// StartAttempt without human plan approval must fail.
	if _, err := store.StartAttempt("fragua", "SMA-163", StartAttemptInput{AttemptID: "att-1", Actor: "worker-1"}); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("StartAttempt without approval err = %v, want ErrApprovalRequired", err)
	}

	// Human approves plan v1.
	clk.Advance(time.Minute)
	if _, err := store.RecordApproval("fragua", "SMA-163", Approval{
		ID:          "app-plan-1",
		Scope:       ApprovalScopePlan,
		Approver:    "seto",
		ActorType:   ActorHuman,
		PlanVersion: 1,
		PlanHash:    planHashV1,
		Decision:    DecisionApproved,
		Reason:      "plan verified",
	}); err != nil {
		t.Fatalf("RecordApproval plan v1 failed: %v", err)
	}

	validPlan, err := store.HasValidPlanApproval("fragua", "SMA-163")
	if err != nil || !validPlan {
		t.Fatalf("HasValidPlanApproval = (%v, %v), want (true, nil)", validPlan, err)
	}

	// Acquire lease and start attempt 1.
	lease, err := store.AcquireLease("fragua", "SMA-163", "worker-1", 10*time.Minute)
	if err != nil {
		t.Fatalf("AcquireLease failed: %v", err)
	}
	att1, err := store.StartAttempt("fragua", "SMA-163", StartAttemptInput{
		AttemptID: "att-1",
		Actor:     "worker-1",
		BaseSHA:   "base000",
		DiffSHA:   "diff111",
		HeadSHA:   "head111",
	})
	if err != nil {
		t.Fatalf("StartAttempt failed: %v", err)
	}
	if att1.Number != 1 || att1.ExecutionStatus != ExecutionRunning || att1.PlanVersion != 1 || att1.PlanHash != planHashV1 {
		t.Fatalf("unexpected attempt 1: %+v", att1)
	}

	// Attach redacted artifact, update CI & acceptance, approve publish.
	artHash := ComputeSHA256([]byte("diff payload"))
	if _, err := store.AttachArtifact("fragua", "SMA-163", Artifact{
		ID:        "art-1",
		Kind:      "diff",
		Path:      "artifacts/att-1.diff",
		SHA256:    artHash,
		SizeBytes: 512,
		Redacted:  true,
	}, "worker-1"); err != nil {
		t.Fatalf("AttachArtifact failed: %v", err)
	}
	if _, err := store.UpdateCIStatus("fragua", "SMA-163", CIPassed, "github-ci"); err != nil {
		t.Fatalf("UpdateCIStatus failed: %v", err)
	}
	if _, err := store.UpdateAcceptanceStatus("fragua", "SMA-163", AcceptanceAccepted, "seto"); err != nil {
		t.Fatalf("UpdateAcceptanceStatus failed: %v", err)
	}
	if _, err := store.RecordApproval("fragua", "SMA-163", Approval{
		ID:        "app-pub-1",
		Scope:     ApprovalScopePublish,
		Approver:  "seto",
		ActorType: ActorHuman,
		TargetSHA: "head111",
		Decision:  DecisionApproved,
		Reason:    "ready to open PR",
	}); err != nil {
		t.Fatalf("RecordApproval publish failed: %v", err)
	}

	beforeTask, err := store.GetTask("fragua", "SMA-163")
	if err != nil {
		t.Fatalf("GetTask before reopen failed: %v", err)
	}
	beforeEvents, err := store.ListEvents("fragua")
	if err != nil {
		t.Fatalf("ListEvents before reopen failed: %v", err)
	}
	if len(beforeEvents) == 0 {
		t.Fatal("expected audit events to be recorded")
	}

	// Re-open a brand-new FileStore on the exact same directory (simulating full process restart).
	reopened, err := NewFileStore(dir, WithClock(clk.Now), WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore reopen failed: %v", err)
	}

	afterTask, err := reopened.GetTask("fragua", "SMA-163")
	if err != nil {
		t.Fatalf("GetTask after reopen failed: %v", err)
	}
	if !reflect.DeepEqual(afterTask, beforeTask) {
		t.Fatalf("task mismatch after reopen:\ngot:  %+v\nwant: %+v", afterTask, beforeTask)
	}

	listed, err := reopened.ListTasks("fragua")
	if err != nil || len(listed) != 1 || listed[0].ID != "SMA-163" {
		t.Fatalf("ListTasks after reopen = (%v, %v), want 1 task SMA-163", listed, err)
	}

	afterLease, err := reopened.InspectLease("fragua", "SMA-163")
	if err != nil {
		t.Fatalf("InspectLease after reopen failed: %v", err)
	}
	if afterLease != lease {
		t.Fatalf("lease mismatch after reopen: got %+v, want %+v", afterLease, lease)
	}
	active, err := reopened.IsLeaseActive("fragua", "SMA-163")
	if err != nil || !active {
		t.Fatalf("IsLeaseActive after reopen = (%v, %v), want (true, nil)", active, err)
	}

	afterEvents, err := reopened.ListEvents("fragua")
	if err != nil {
		t.Fatalf("ListEvents after reopen failed: %v", err)
	}
	if !reflect.DeepEqual(afterEvents, beforeEvents) {
		t.Fatalf("events mismatch after reopen:\ngot:  %+v\nwant: %+v", afterEvents, beforeEvents)
	}

	// Appending another event after reopen continues monotonic Seq without resetting to 1.
	clk.Advance(time.Minute)
	if _, err := reopened.TransitionExecution("fragua", "SMA-163", ExecutionCompleted, "all tests green", "worker-1"); err != nil {
		t.Fatalf("TransitionExecution after reopen failed: %v", err)
	}
	finalEvents, err := reopened.ListEvents("fragua")
	if err != nil {
		t.Fatalf("ListEvents final failed: %v", err)
	}
	if len(finalEvents) != len(beforeEvents)+1 {
		t.Fatalf("event count = %d, want %d", len(finalEvents), len(beforeEvents)+1)
	}
	for i, ev := range finalEvents {
		wantSeq := uint64(i + 1)
		if ev.Seq != wantSeq {
			t.Fatalf("event[%d].Seq = %d, want %d", i, ev.Seq, wantSeq)
		}
	}

	// Verify no leftover temp files in project directory.
	for _, sub := range []string{"tasks", "leases"} {
		entries, err := os.ReadDir(filepath.Join(dir, "projects", "fragua", sub))
		if err != nil {
			t.Fatalf("ReadDir %s failed: %v", sub, err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".tmp-") {
				t.Fatalf("leftover temp file found in %s: %s", sub, e.Name())
			}
		}
	}
}

func TestFileStore_PlanModificationInvalidatesPlanApproval(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC))
	store, err := NewFileStore(dir, WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	if _, err := store.CreateTask(Task{ID: "task-1", ProjectID: "proj-a", Title: "Plan invalidation"}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	if _, err := store.TransitionExecution("proj-a", "task-1", ExecutionPlanning, "plan", "orch"); err != nil {
		t.Fatalf("TransitionExecution failed: %v", err)
	}
	h1 := ComputeSHA256([]byte("plan v1"))
	if _, err := store.RecordPlan("proj-a", "task-1", PlanRevision{Summary: "plan v1", ContentHash: h1}, "planner"); err != nil {
		t.Fatalf("RecordPlan v1 failed: %v", err)
	}
	if _, err := store.TransitionExecution("proj-a", "task-1", ExecutionAwaitingPlanApproval, "await", "orch"); err != nil {
		t.Fatalf("TransitionExecution failed: %v", err)
	}
	if _, err := store.RecordApproval("proj-a", "task-1", Approval{
		ID:          "app-1",
		Scope:       ApprovalScopePlan,
		Approver:    "seto",
		ActorType:   ActorHuman,
		PlanVersion: 1,
		PlanHash:    h1,
		Decision:    DecisionApproved,
	}); err != nil {
		t.Fatalf("RecordApproval v1 failed: %v", err)
	}

	ok, err := store.HasValidPlanApproval("proj-a", "task-1")
	if err != nil || !ok {
		t.Fatalf("HasValidPlanApproval v1 = (%v, %v), want (true, nil)", ok, err)
	}

	// Modify plan (v2): previous approval MUST immediately become invalid.
	h2 := ComputeSHA256([]byte("plan v2 with extra file"))
	if _, err := store.RecordPlan("proj-a", "task-1", PlanRevision{Summary: "plan v2 with extra file", ContentHash: h2}, "planner"); err != nil {
		t.Fatalf("RecordPlan v2 failed: %v", err)
	}

	ok, err = store.HasValidPlanApproval("proj-a", "task-1")
	if err != nil || ok {
		t.Fatalf("HasValidPlanApproval after plan v2 = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := store.StartAttempt("proj-a", "task-1", StartAttemptInput{AttemptID: "att-1", Actor: "worker"}); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("StartAttempt with invalidated plan approval err = %v, want ErrApprovalRequired", err)
	}

	// Approving stale plan v1 must be rejected.
	if _, err := store.RecordApproval("proj-a", "task-1", Approval{
		ID:          "app-stale",
		Scope:       ApprovalScopePlan,
		Approver:    "seto",
		ActorType:   ActorHuman,
		PlanVersion: 1,
		PlanHash:    h1,
		Decision:    DecisionApproved,
	}); !errors.Is(err, ErrInvalidApproval) {
		t.Fatalf("RecordApproval for stale plan v1 err = %v, want ErrInvalidApproval", err)
	}

	// Approving v2 restores eligibility and allows StartAttempt.
	if _, err := store.RecordApproval("proj-a", "task-1", Approval{
		ID:          "app-2",
		Scope:       ApprovalScopePlan,
		Approver:    "seto",
		ActorType:   ActorHuman,
		PlanVersion: 2,
		PlanHash:    h2,
		Decision:    DecisionApproved,
	}); err != nil {
		t.Fatalf("RecordApproval v2 failed: %v", err)
	}
	if _, err := store.StartAttempt("proj-a", "task-1", StartAttemptInput{AttemptID: "att-1", Actor: "worker"}); err != nil {
		t.Fatalf("StartAttempt after v2 approval failed: %v", err)
	}
}

func TestFileStore_SHAChangeInvalidatesPublishApproval(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	if _, err := store.CreateTask(Task{
		ID:        "task-pub",
		ProjectID: "proj-a",
		Title:     "Publish gate",
		BaseSHA:   "base-1",
		DiffSHA:   "diff-1",
		HeadSHA:   "head-1",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}

	if _, err := store.RecordApproval("proj-a", "task-pub", Approval{
		ID:        "pub-1",
		Scope:     ApprovalScopePublish,
		Approver:  "seto",
		ActorType: ActorHuman,
		TargetSHA: "head-1",
		Decision:  DecisionApproved,
	}); err != nil {
		t.Fatalf("RecordApproval publish 1 failed: %v", err)
	}

	ok, err := store.HasValidPublishApproval("proj-a", "task-pub")
	if err != nil || !ok {
		t.Fatalf("HasValidPublishApproval initial = (%v, %v), want (true, nil)", ok, err)
	}

	// Changing DiffSHA alone invalidates publish approval.
	if _, err := store.UpdateTaskSHAs("proj-a", "task-pub", "", "diff-2", "", "worker"); err != nil {
		t.Fatalf("UpdateTaskSHAs diff failed: %v", err)
	}
	ok, err = store.HasValidPublishApproval("proj-a", "task-pub")
	if err != nil || ok {
		t.Fatalf("HasValidPublishApproval after DiffSHA change = (%v, %v), want (false, nil)", ok, err)
	}

	// Re-approve for new DiffSHA / HeadSHA.
	if _, err := store.RecordApproval("proj-a", "task-pub", Approval{
		ID:        "pub-2",
		Scope:     ApprovalScopePublish,
		Approver:  "seto",
		ActorType: ActorHuman,
		TargetSHA: "diff-2",
		Decision:  DecisionApproved,
	}); err != nil {
		t.Fatalf("RecordApproval publish 2 failed: %v", err)
	}
	ok, err = store.HasValidPublishApproval("proj-a", "task-pub")
	if err != nil || !ok {
		t.Fatalf("HasValidPublishApproval after re-approval = (%v, %v), want (true, nil)", ok, err)
	}

	// Changing HeadSHA alone also invalidates publish approval.
	if _, err := store.UpdateTaskSHAs("proj-a", "task-pub", "", "", "head-2", "worker"); err != nil {
		t.Fatalf("UpdateTaskSHAs head failed: %v", err)
	}
	ok, err = store.HasValidPublishApproval("proj-a", "task-pub")
	if err != nil || ok {
		t.Fatalf("HasValidPublishApproval after HeadSHA change = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestFileStore_RejectsModelAndAgentSelfApproval(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	if _, err := store.CreateTask(Task{
		ID:        "task-sec",
		ProjectID: "proj-a",
		Title:     "No self approval",
		DiffSHA:   "diff-1",
		HeadSHA:   "head-1",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	h1 := ComputeSHA256([]byte("plan"))
	if _, err := store.RecordPlan("proj-a", "task-sec", PlanRevision{Summary: "plan", ContentHash: h1}, "planner"); err != nil {
		t.Fatalf("RecordPlan failed: %v", err)
	}

	for _, actorType := range []ActorType{ActorModel, ActorAgent, ActorSystem, ""} {
		_, err := store.RecordApproval("proj-a", "task-sec", Approval{
			ID:          ApprovalID(fmt.Sprintf("app-plan-%s", strings.ReplaceAll(string(actorType), "", "x"))),
			Scope:       ApprovalScopePlan,
			Approver:    "autonomous-model",
			ActorType:   actorType,
			PlanVersion: 1,
			PlanHash:    h1,
			Decision:    DecisionApproved,
		})
		if !errors.Is(err, ErrSelfApprovalForbidden) {
			t.Errorf("plan self-approval ActorType=%q err=%v, want ErrSelfApprovalForbidden", actorType, err)
		}

		_, err = store.RecordApproval("proj-a", "task-sec", Approval{
			ID:        "app-pub-bad",
			Scope:     ApprovalScopePublish,
			Approver:  "autonomous-agent",
			ActorType: actorType,
			TargetSHA: "head-1",
			Decision:  DecisionApproved,
		})
		if !errors.Is(err, ErrSelfApprovalForbidden) {
			t.Errorf("publish self-approval ActorType=%q err=%v, want ErrSelfApprovalForbidden", actorType, err)
		}
	}

	okPlan, _ := store.HasValidPlanApproval("proj-a", "task-sec")
	okPub, _ := store.HasValidPublishApproval("proj-a", "task-sec")
	if okPlan || okPub {
		t.Fatalf("non-human actors must never grant approvals: plan=%v pub=%v", okPlan, okPub)
	}
}

func TestFileStore_StrictCrossProjectIsolation(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir, WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	// Create tasks with the SAME TaskID in two separate projects plus a unique task in proj-b.
	if _, err := store.CreateTask(Task{ID: "shared-1", ProjectID: "proj-a", Title: "Alpha task"}, "alice"); err != nil {
		t.Fatalf("CreateTask proj-a failed: %v", err)
	}
	if _, err := store.CreateTask(Task{ID: "shared-1", ProjectID: "proj-b", Title: "Beta task"}, "bob"); err != nil {
		t.Fatalf("CreateTask proj-b failed: %v", err)
	}
	if _, err := store.CreateTask(Task{ID: "secret-b", ProjectID: "proj-b", Title: "Beta secret"}, "bob"); err != nil {
		t.Fatalf("CreateTask proj-b secret failed: %v", err)
	}

	// Project A cannot read or mutate Project B's task.
	if _, err := store.GetTask("proj-a", "secret-b"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("proj-a GetTask(secret-b) err = %v, want ErrTaskNotFound", err)
	}
	if _, err := store.TransitionExecution("proj-a", "secret-b", ExecutionPlanning, "hijack", "alice"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("proj-a TransitionExecution(secret-b) err = %v, want ErrTaskNotFound", err)
	}
	if _, err := store.UpdateCIStatus("proj-a", "secret-b", CIPassed, "alice"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("proj-a UpdateCIStatus(secret-b) err = %v, want ErrTaskNotFound", err)
	}

	// ListTasks returns strictly per-project tasks.
	tasksA, err := store.ListTasks("proj-a")
	if err != nil || len(tasksA) != 1 || tasksA[0].Title != "Alpha task" {
		t.Fatalf("proj-a ListTasks = (%+v, %v), want only Alpha task", tasksA, err)
	}
	tasksB, err := store.ListTasks("proj-b")
	if err != nil || len(tasksB) != 2 {
		t.Fatalf("proj-b ListTasks = (%d tasks, %v), want 2", len(tasksB), err)
	}

	// Leases are isolated per project even with concurrency=1 enabled.
	leaseA, err := store.AcquireLease("proj-a", "shared-1", "worker-a", time.Minute)
	if err != nil {
		t.Fatalf("AcquireLease proj-a failed: %v", err)
	}
	leaseB, err := store.AcquireLease("proj-b", "shared-1", "worker-b", time.Minute)
	if err != nil {
		t.Fatalf("AcquireLease proj-b failed: %v", err)
	}
	if err := store.ReleaseLease("proj-a", "shared-1", leaseB.Token); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("proj-b token must not release proj-a lease, got %v", err)
	}
	if _, err := store.InspectLease("proj-a", "secret-b"); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("proj-a InspectLease(secret-b) err = %v, want ErrLeaseNotFound", err)
	}
	if err := store.ReleaseLease("proj-a", "shared-1", leaseA.Token); err != nil {
		t.Fatalf("ReleaseLease proj-a failed: %v", err)
	}

	// Events are strictly isolated per project.
	eventsA, err := store.ListEvents("proj-a")
	if err != nil {
		t.Fatalf("ListEvents proj-a failed: %v", err)
	}
	for _, ev := range eventsA {
		if ev.ProjectID != "proj-a" || ev.TaskID == "secret-b" {
			t.Fatalf("cross-project event leak in proj-a: %+v", ev)
		}
	}
	eventsB, err := store.ListEvents("proj-b")
	if err != nil {
		t.Fatalf("ListEvents proj-b failed: %v", err)
	}
	for _, ev := range eventsB {
		if ev.ProjectID != "proj-b" {
			t.Fatalf("cross-project event leak in proj-b: %+v", ev)
		}
	}

	// Verify on-disk directory layout <root>/projects/<projectID>/...
	for _, p := range []string{
		filepath.Join(dir, "projects", "proj-a", "tasks", "shared-1.json"),
		filepath.Join(dir, "projects", "proj-a", "events.jsonl"),
		filepath.Join(dir, "projects", "proj-b", "tasks", "secret-b.json"),
		filepath.Join(dir, "projects", "proj-b", "events.jsonl"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected isolated path %s to exist: %v", p, err)
		}
	}
}

func TestFileStore_InterruptedUnknownAndUncertainOpsPreventFalseSuccess(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
	store, err := NewFileStore(dir, WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	// Prepare approved task and start attempt.
	if _, err := store.CreateTask(Task{ID: "task-crash", ProjectID: "proj-a", Title: "Crash recovery"}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	_, _ = store.TransitionExecution("proj-a", "task-crash", ExecutionPlanning, "plan", "orch")
	h1 := ComputeSHA256([]byte("plan"))
	_, _ = store.RecordPlan("proj-a", "task-crash", PlanRevision{Summary: "plan", ContentHash: h1}, "planner")
	_, _ = store.TransitionExecution("proj-a", "task-crash", ExecutionAwaitingPlanApproval, "await", "orch")
	_, _ = store.RecordApproval("proj-a", "task-crash", Approval{
		ID: "app-1", Scope: ApprovalScopePlan, Approver: "seto", ActorType: ActorHuman,
		PlanVersion: 1, PlanHash: h1, Decision: DecisionApproved,
	})
	if _, err := store.StartAttempt("proj-a", "task-crash", StartAttemptInput{AttemptID: "att-1", Actor: "worker"}); err != nil {
		t.Fatalf("StartAttempt failed: %v", err)
	}

	// Record uncertain side-effecting op and mark attempt interrupted.
	if _, err := store.RecordUncertainOp("proj-a", "task-crash", "att-1", UncertainOperation{
		ID:     "op-push-1",
		Kind:   "git_push",
		Intent: "push feat branch",
		Notes:  "worker crashed before confirmation",
	}, "worker"); err != nil {
		t.Fatalf("RecordUncertainOp failed: %v", err)
	}
	if _, err := store.TransitionExecution("proj-a", "task-crash", ExecutionInterrupted, "SIGKILL during push", "supervisor"); err != nil {
		t.Fatalf("TransitionExecution running->interrupted failed: %v", err)
	}

	// Re-open store to verify interrupted + uncertain op persisted cleanly.
	reopened, err := NewFileStore(dir, WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore reopen failed: %v", err)
	}
	task, err := reopened.GetTask("proj-a", "task-crash")
	if err != nil {
		t.Fatalf("GetTask failed: %v", err)
	}
	if task.ExecutionStatus != ExecutionInterrupted || task.Attempts[0].ExecutionStatus != ExecutionInterrupted {
		t.Fatalf("expected interrupted state persisted: task=%q attempt=%q", task.ExecutionStatus, task.Attempts[0].ExecutionStatus)
	}
	if len(task.Attempts[0].UncertainOps) != 1 || task.Attempts[0].UncertainOps[0].Outcome != OutcomeUnknown {
		t.Fatalf("expected persisted unknown uncertain op, got %+v", task.Attempts[0].UncertainOps)
	}

	// interrupted CANNOT silently transition to completed.
	if _, err := reopened.TransitionExecution("proj-a", "task-crash", ExecutionCompleted, "false success", "supervisor"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("interrupted->completed err = %v, want ErrInvalidTransition", err)
	}

	// Re-enter running via reconciliation, but STILL cannot complete while uncertain op is unresolved!
	if _, err := reopened.TransitionExecution("proj-a", "task-crash", ExecutionRunning, "reconciling", "supervisor"); err != nil {
		t.Fatalf("interrupted->running reconciliation failed: %v", err)
	}
	if _, err := reopened.TransitionExecution("proj-a", "task-crash", ExecutionCompleted, "premature complete", "supervisor"); !errors.Is(err, ErrUnresolvedUncertainOp) {
		t.Fatalf("running->completed with unresolved op err = %v, want ErrUnresolvedUncertainOp", err)
	}

	// Cannot resolve an uncertain op back to unknown.
	if _, err := reopened.ResolveUncertainOp("proj-a", "task-crash", "att-1", "op-push-1", OutcomeUnknown, "still unsure", "supervisor"); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("ResolveUncertainOp(OutcomeUnknown) err = %v, want ErrInvalidRecord", err)
	}

	// Confirm the uncertain op, then completion succeeds.
	resolved, err := reopened.ResolveUncertainOp("proj-a", "task-crash", "att-1", "op-push-1", OutcomeConfirmedNotApplied, "remote ref absent", "supervisor")
	if err != nil {
		t.Fatalf("ResolveUncertainOp failed: %v", err)
	}
	if resolved.Outcome != OutcomeConfirmedNotApplied || resolved.ResolvedAt == nil {
		t.Fatalf("unexpected resolved op: %+v", resolved)
	}
	completed, err := reopened.TransitionExecution("proj-a", "task-crash", ExecutionCompleted, "reconciled and verified", "supervisor")
	if err != nil {
		t.Fatalf("TransitionExecution running->completed after resolution failed: %v", err)
	}
	if completed.ExecutionStatus != ExecutionCompleted || completed.Attempts[0].ExecutionStatus != ExecutionCompleted {
		t.Fatalf("expected completed status, got task=%q attempt=%q", completed.ExecutionStatus, completed.Attempts[0].ExecutionStatus)
	}

	// Also verify unknown execution status cannot silently complete.
	if _, err := reopened.CreateTask(Task{ID: "task-unk", ProjectID: "proj-a", Title: "Unknown state"}, "seto"); err != nil {
		t.Fatalf("CreateTask unknown failed: %v", err)
	}
	_, _ = reopened.TransitionExecution("proj-a", "task-unk", ExecutionPlanning, "plan", "orch")
	_, _ = reopened.TransitionExecution("proj-a", "task-unk", ExecutionUnknown, "lost contact with VM", "supervisor")
	if _, err := reopened.TransitionExecution("proj-a", "task-unk", ExecutionCompleted, "false success", "supervisor"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("unknown->completed err = %v, want ErrInvalidTransition", err)
	}
	if _, err := reopened.TransitionExecution("proj-a", "task-unk", ExecutionFailed, "confirmed dead", "supervisor"); err != nil {
		t.Fatalf("unknown->failed failed: %v", err)
	}
}

func TestFileStore_StatusDimensionsAreStrictlyIndependent(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	if _, err := store.CreateTask(Task{ID: "task-sep", ProjectID: "proj-a", Title: "Status separation"}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}

	// Updating CIStatus must NOT touch ExecutionStatus or AcceptanceStatus.
	t1, err := store.UpdateCIStatus("proj-a", "task-sep", CIPassed, "github-ci")
	if err != nil {
		t.Fatalf("UpdateCIStatus failed: %v", err)
	}
	if t1.CIStatus != CIPassed || t1.ExecutionStatus != ExecutionQueued || t1.AcceptanceStatus != AcceptancePending {
		t.Fatalf("UpdateCIStatus mutated unrelated status: exec=%q ci=%q acc=%q", t1.ExecutionStatus, t1.CIStatus, t1.AcceptanceStatus)
	}

	// Updating AcceptanceStatus must NOT touch ExecutionStatus or CIStatus.
	t2, err := store.UpdateAcceptanceStatus("proj-a", "task-sep", AcceptanceChangesRequested, "seto")
	if err != nil {
		t.Fatalf("UpdateAcceptanceStatus failed: %v", err)
	}
	if t2.AcceptanceStatus != AcceptanceChangesRequested || t2.ExecutionStatus != ExecutionQueued || t2.CIStatus != CIPassed {
		t.Fatalf("UpdateAcceptanceStatus mutated unrelated status: exec=%q ci=%q acc=%q", t2.ExecutionStatus, t2.CIStatus, t2.AcceptanceStatus)
	}

	// Transitioning ExecutionStatus must NOT touch CIStatus or AcceptanceStatus.
	t3, err := store.TransitionExecution("proj-a", "task-sep", ExecutionPlanning, "re-plan", "orch")
	if err != nil {
		t.Fatalf("TransitionExecution failed: %v", err)
	}
	if t3.ExecutionStatus != ExecutionPlanning || t3.CIStatus != CIPassed || t3.AcceptanceStatus != AcceptanceChangesRequested {
		t.Fatalf("TransitionExecution mutated unrelated status: exec=%q ci=%q acc=%q", t3.ExecutionStatus, t3.CIStatus, t3.AcceptanceStatus)
	}
}

func TestFileStore_ConcurrentAccessRaceFree(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	const n = 12
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			tid := TaskID(fmt.Sprintf("task-%d", idx))
			if _, err := store.CreateTask(Task{
				ID:        tid,
				ProjectID: "proj-concurrent",
				Title:     fmt.Sprintf("Task %d", idx),
			}, "worker"); err != nil {
				t.Errorf("CreateTask %s failed: %v", tid, err)
				return
			}
			if _, err := store.UpdateCIStatus("proj-concurrent", tid, CIPending, "ci"); err != nil {
				t.Errorf("UpdateCIStatus %s failed: %v", tid, err)
				return
			}
			if _, err := store.UpdateAcceptanceStatus("proj-concurrent", tid, AcceptancePending, "human"); err != nil {
				t.Errorf("UpdateAcceptanceStatus %s failed: %v", tid, err)
				return
			}
		}()
	}
	wg.Wait()

	tasks, err := store.ListTasks("proj-concurrent")
	if err != nil || len(tasks) != n {
		t.Fatalf("ListTasks = (%d, %v), want %d", len(tasks), err, n)
	}
	events, err := store.ListEvents("proj-concurrent")
	if err != nil || len(events) != n*3 {
		t.Fatalf("ListEvents = (%d, %v), want %d", len(events), err, n*3)
	}
	for i, ev := range events {
		if ev.Seq != uint64(i+1) {
			t.Fatalf("event[%d].Seq = %d, want %d", i, ev.Seq, i+1)
		}
	}
}

func TestFileStore_EdgeCasesValidationAndRevocation(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC))
	store, err := NewFileStore(dir, WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	if _, err := NewFileStore("   "); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("NewFileStore empty rootDir err = %v, want ErrInvalidRecord", err)
	}

	// Reject bad initial states, empty title, bad IDs.
	if _, err := store.CreateTask(Task{ID: "../bad", ProjectID: "proj-a", Title: "x"}, "seto"); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("CreateTask bad ID err = %v, want ErrInvalidID", err)
	}
	if _, err := store.CreateTask(Task{ID: "t1", ProjectID: "proj-a", Title: ""}, "seto"); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("CreateTask empty title err = %v, want ErrInvalidRecord", err)
	}
	if _, err := store.CreateTask(Task{ID: "t1", ProjectID: "proj-a", Title: "x", ExecutionStatus: ExecutionCompleted}, "seto"); !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("CreateTask non-queued err = %v, want ErrInvalidStatus", err)
	}

	// Create valid task and reject duplicate creation.
	if _, err := store.CreateTask(Task{ID: "t1", ProjectID: "proj-a", Title: "Edge cases"}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	if _, err := store.CreateTask(Task{ID: "t1", ProjectID: "proj-a", Title: "Dup"}, "seto"); !errors.Is(err, ErrTaskAlreadyExists) {
		t.Fatalf("duplicate CreateTask err = %v, want ErrTaskAlreadyExists", err)
	}

	// Reject plan approval before any plan exists, and publish approval without SHAs.
	if _, err := store.RecordApproval("proj-a", "t1", Approval{
		ID: "a1", Scope: ApprovalScopePlan, Approver: "seto", ActorType: ActorHuman,
		PlanVersion: 1, PlanHash: "abc", Decision: DecisionApproved,
	}); !errors.Is(err, ErrInvalidApproval) {
		t.Fatalf("plan approval before plan err = %v, want ErrInvalidApproval", err)
	}
	if _, err := store.RecordApproval("proj-a", "t1", Approval{
		ID: "a2", Scope: ApprovalScopePublish, Approver: "seto", ActorType: ActorHuman,
		TargetSHA: "abc", Decision: DecisionApproved,
	}); !errors.Is(err, ErrInvalidApproval) {
		t.Fatalf("publish approval without SHAs err = %v, want ErrInvalidApproval", err)
	}

	// Record plan v1, approve, then explicitly reject -> revokes plan approval.
	h1 := ComputeSHA256([]byte("plan-edge"))
	_, _ = store.TransitionExecution("proj-a", "t1", ExecutionPlanning, "plan", "orch")
	if _, err := store.RecordPlan("proj-a", "t1", PlanRevision{Version: 99, Summary: "bad ver", ContentHash: h1}, "planner"); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("non-monotonic plan version err = %v, want ErrInvalidRecord", err)
	}
	if _, err := store.RecordPlan("proj-a", "t1", PlanRevision{Summary: "plan-edge", ContentHash: h1}, "planner"); err != nil {
		t.Fatalf("RecordPlan failed: %v", err)
	}
	_, _ = store.TransitionExecution("proj-a", "t1", ExecutionAwaitingPlanApproval, "await", "orch")
	if _, err := store.RecordApproval("proj-a", "t1", Approval{
		ID: "app-1", Scope: ApprovalScopePlan, Approver: "seto", ActorType: ActorHuman,
		PlanVersion: 1, PlanHash: h1, Decision: DecisionApproved,
	}); err != nil {
		t.Fatalf("RecordApproval failed: %v", err)
	}
	// Duplicate approval ID rejected.
	if _, err := store.RecordApproval("proj-a", "t1", Approval{
		ID: "app-1", Scope: ApprovalScopePlan, Approver: "seto", ActorType: ActorHuman,
		PlanVersion: 1, PlanHash: h1, Decision: DecisionApproved,
	}); !errors.Is(err, ErrDuplicateRecord) {
		t.Fatalf("duplicate approval err = %v, want ErrDuplicateRecord", err)
	}
	// Newer rejection revokes earlier approval and blocks TransitionExecution -> running.
	if _, err := store.RecordApproval("proj-a", "t1", Approval{
		ID: "app-2", Scope: ApprovalScopePlan, Approver: "seto", ActorType: ActorHuman,
		PlanVersion: 1, PlanHash: h1, Decision: DecisionRejected, Reason: "rethink scope",
	}); err != nil {
		t.Fatalf("RecordApproval reject failed: %v", err)
	}
	if ok, _ := store.HasValidPlanApproval("proj-a", "t1"); ok {
		t.Fatal("human rejection must revoke prior plan approval")
	}
	if _, err := store.TransitionExecution("proj-a", "t1", ExecutionRunning, "bypass", "worker"); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("TransitionExecution->running after rejection err = %v, want ErrApprovalRequired", err)
	}

	// Re-approve, start attempt, check duplicate attempt / uncertain op / artifact errors.
	_, _ = store.RecordApproval("proj-a", "t1", Approval{
		ID: "app-3", Scope: ApprovalScopePlan, Approver: "seto", ActorType: ActorHuman,
		PlanVersion: 1, PlanHash: h1, Decision: DecisionApproved,
	})
	if _, err := store.StartAttempt("proj-a", "t1", StartAttemptInput{AttemptID: "att-1", Actor: "worker"}); err != nil {
		t.Fatalf("StartAttempt failed: %v", err)
	}
	if _, err := store.StartAttempt("proj-a", "t1", StartAttemptInput{AttemptID: "att-1", Actor: "worker"}); !errors.Is(err, ErrDuplicateRecord) {
		t.Fatalf("duplicate attempt err = %v, want ErrDuplicateRecord", err)
	}
	if _, err := store.RecordUncertainOp("proj-a", "t1", "missing-att", UncertainOperation{ID: "op-1", Kind: "cmd", Intent: "x"}, "worker"); !errors.Is(err, ErrAttemptNotFound) {
		t.Fatalf("missing attempt RecordUncertainOp err = %v, want ErrAttemptNotFound", err)
	}
	if _, err := store.RecordUncertainOp("proj-a", "t1", "att-1", UncertainOperation{ID: "op-1", Kind: "cmd", Intent: "x"}, "worker"); err != nil {
		t.Fatalf("RecordUncertainOp failed: %v", err)
	}
	if _, err := store.RecordUncertainOp("proj-a", "t1", "att-1", UncertainOperation{ID: "op-1", Kind: "cmd", Intent: "x"}, "worker"); !errors.Is(err, ErrDuplicateRecord) {
		t.Fatalf("duplicate uncertain op err = %v, want ErrDuplicateRecord", err)
	}
	if _, err := store.ResolveUncertainOp("proj-a", "t1", "att-1", "missing-op", OutcomeConfirmedApplied, "ok", "worker"); !errors.Is(err, ErrUncertainOpNotFound) {
		t.Fatalf("missing op ResolveUncertainOp err = %v, want ErrUncertainOpNotFound", err)
	}

	// Duplicate artifact ID rejected; invalid CI & acceptance status rejected.
	art := Artifact{ID: "art-1", Kind: "log", Path: "logs/run.txt", SHA256: ComputeSHA256([]byte("log")), SizeBytes: 3, Redacted: true}
	if _, err := store.AttachArtifact("proj-a", "t1", art, "worker"); err != nil {
		t.Fatalf("AttachArtifact failed: %v", err)
	}
	if _, err := store.AttachArtifact("proj-a", "t1", art, "worker"); !errors.Is(err, ErrDuplicateRecord) {
		t.Fatalf("duplicate artifact err = %v, want ErrDuplicateRecord", err)
	}
	if _, err := store.UpdateCIStatus("proj-a", "t1", CIStatus("invalid"), "ci"); !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("invalid CI status err = %v, want ErrInvalidStatus", err)
	}
	if _, err := store.UpdateAcceptanceStatus("proj-a", "t1", AcceptanceStatus("invalid"), "seto"); !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("invalid acceptance status err = %v, want ErrInvalidStatus", err)
	}

	// Store-level lease renewal records lease_renewed event.
	lease, err := store.AcquireLease("proj-a", "t1", "worker-1", 30*time.Second)
	if err != nil {
		t.Fatalf("AcquireLease failed: %v", err)
	}
	clk.Advance(10 * time.Second)
	if _, err := store.RenewLease("proj-a", "t1", lease.Token, 30*time.Second); err != nil {
		t.Fatalf("RenewLease failed: %v", err)
	}
	if err := store.ReleaseLease("proj-a", "t1", lease.Token); err != nil {
		t.Fatalf("ReleaseLease failed: %v", err)
	}

	events, err := store.ListEvents("proj-a")
	if err != nil {
		t.Fatalf("ListEvents failed: %v", err)
	}
	var sawRenewed bool
	for _, ev := range events {
		if ev.Type == "lease_renewed" {
			sawRenewed = true
			break
		}
	}
	if !sawRenewed {
		t.Fatal("expected lease_renewed audit event in events.jsonl")
	}

	// Empty project returns empty slices cleanly.
	emptyTasks, err := store.ListTasks("proj-empty")
	if err != nil || len(emptyTasks) != 0 {
		t.Fatalf("ListTasks empty project = (%v, %v), want empty", emptyTasks, err)
	}
	emptyEvents, err := store.ListEvents("proj-empty")
	if err != nil || len(emptyEvents) != 0 {
		t.Fatalf("ListEvents empty project = (%v, %v), want empty", emptyEvents, err)
	}
}

func TestFileStore_RecordAuditEventAndStrictBoundSHA(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC))
	store, err := NewFileStore(dir, WithClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	if _, err := store.CreateTask(Task{
		ID:        "task-sha",
		ProjectID: "proj-a",
		Title:     "Strict SHA binding",
		DiffSHA:   "diff-1",
		HeadSHA:   "head-1",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}

	// Recording a custom audit event appends to events.jsonl strictly scoped to project.
	if err := store.RecordAuditEvent("proj-a", "task-sha", "approval_rejected_non_human", "agent-1", map[string]any{
		"actor_type": "agent",
	}); err != nil {
		t.Fatalf("RecordAuditEvent failed: %v", err)
	}
	if err := store.RecordAuditEvent("../bad", "task-sha", "ev", "a", nil); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("RecordAuditEvent invalid project err = %v, want ErrInvalidID", err)
	}
	if err := store.RecordAuditEvent("proj-a", "../bad", "ev", "a", nil); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("RecordAuditEvent invalid task err = %v, want ErrInvalidID", err)
	}
	if err := store.RecordAuditEvent("proj-a", "task-sha", "   ", "a", nil); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("RecordAuditEvent empty type err = %v, want ErrInvalidRecord", err)
	}

	eventsA, err := store.ListEvents("proj-a")
	if err != nil {
		t.Fatalf("ListEvents proj-a failed: %v", err)
	}
	if len(eventsA) != 2 || eventsA[1].Type != "approval_rejected_non_human" || eventsA[1].Seq != 2 {
		t.Fatalf("unexpected proj-a events: %+v", eventsA)
	}
	eventsB, err := store.ListEvents("proj-b")
	if err != nil || len(eventsB) != 0 {
		t.Fatalf("proj-b events leaked: (%+v, %v)", eventsB, err)
	}

	// Explicit BoundDiffSHA mismatch must fail even when TargetSHA == HeadSHA.
	if _, err := store.RecordApproval("proj-a", "task-sha", Approval{
		ID:           "pub-stale-diff",
		Scope:        ApprovalScopePublish,
		Approver:     "seto",
		ActorType:    ActorHuman,
		TargetSHA:    "head-1",
		BoundDiffSHA: "diff-stale",
		BoundHeadSHA: "head-1",
		Decision:     DecisionApproved,
	}); !errors.Is(err, ErrInvalidApproval) {
		t.Fatalf("RecordApproval stale BoundDiffSHA err = %v, want ErrInvalidApproval", err)
	}

	// Explicit BoundHeadSHA mismatch must fail even when TargetSHA == DiffSHA.
	if _, err := store.RecordApproval("proj-a", "task-sha", Approval{
		ID:           "pub-stale-head",
		Scope:        ApprovalScopePublish,
		Approver:     "seto",
		ActorType:    ActorHuman,
		TargetSHA:    "diff-1",
		BoundDiffSHA: "diff-1",
		BoundHeadSHA: "head-stale",
		Decision:     DecisionApproved,
	}); !errors.Is(err, ErrInvalidApproval) {
		t.Fatalf("RecordApproval stale BoundHeadSHA err = %v, want ErrInvalidApproval", err)
	}

	// Exact match on both BoundDiffSHA and BoundHeadSHA succeeds.
	if _, err := store.RecordApproval("proj-a", "task-sha", Approval{
		ID:           "pub-exact",
		Scope:        ApprovalScopePublish,
		Approver:     "seto",
		ActorType:    ActorHuman,
		TargetSHA:    "head-1",
		BoundDiffSHA: "diff-1",
		BoundHeadSHA: "head-1",
		Decision:     DecisionApproved,
	}); err != nil {
		t.Fatalf("RecordApproval exact SHAs failed: %v", err)
	}
}

func TestFileStore_ListProjects(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	// Empty state dir returns empty non-nil slice.
	projects, err := store.ListProjects()
	if err != nil {
		t.Fatalf("ListProjects empty failed: %v", err)
	}
	if projects == nil || len(projects) != 0 {
		t.Fatalf("ListProjects empty = %#v, want non-nil empty slice", projects)
	}

	// Create tasks across multiple projects out of alphabetical order.
	for _, pid := range []ProjectID{"zeta", "alpha", "mid-1"} {
		if _, err := store.CreateTask(Task{
			ID:        "t1",
			ProjectID: pid,
			Title:     "Task for " + string(pid),
		}, "seto"); err != nil {
			t.Fatalf("CreateTask %s failed: %v", pid, err)
		}
	}

	// Stray files and invalid directory names under projects/ must be ignored safely.
	if err := os.MkdirAll(filepath.Join(dir, "projects", ".hidden"), 0o700); err != nil {
		t.Fatalf("mkdir hidden: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "projects", "-bad-prefix"), 0o700); err != nil {
		t.Fatalf("mkdir bad: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "projects", "stray.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write stray: %v", err)
	}

	projects, err = store.ListProjects()
	if err != nil {
		t.Fatalf("ListProjects populated failed: %v", err)
	}
	want := []ProjectID{"alpha", "mid-1", "zeta"}
	if len(projects) != len(want) {
		t.Fatalf("ListProjects = %v, want %v", projects, want)
	}
	for i := range want {
		if projects[i] != want[i] {
			t.Fatalf("ListProjects[%d] = %q, want %q", i, projects[i], want[i])
		}
	}
}
