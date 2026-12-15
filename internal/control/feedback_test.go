package control

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/state"
)

func setupFeedbackFixture(t *testing.T) (*state.FileStore, string, state.ProjectID, state.TaskID) {
	t.Helper()

	rootDir := filepath.Join(t.TempDir(), "state")
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		now = now.Add(time.Second)
		return now
	}

	store, err := state.NewFileStore(rootDir, state.WithClock(clock))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	proj := state.ProjectID("proj-feedback")
	taskID := state.TaskID("task-001")

	if _, err := store.CreateTask(state.Task{
		ID:        taskID,
		ProjectID: proj,
		Title:     "Implement bounded feature",
	}, "human-alice"); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := store.TransitionExecution(proj, taskID, state.ExecutionPlanning, "drafting plan", "worker"); err != nil {
		t.Fatalf("TransitionExecution planning: %v", err)
	}
	plan1, err := store.RecordPlan(proj, taskID, state.PlanRevision{
		Version:     1,
		Summary:     "Initial plan v1",
		ContentHash: state.ComputeSHA256([]byte("Initial plan v1")),
	}, "worker")
	if err != nil {
		t.Fatalf("RecordPlan v1: %v", err)
	}
	if _, err := store.TransitionExecution(proj, taskID, state.ExecutionAwaitingPlanApproval, "ready for human review", "worker"); err != nil {
		t.Fatalf("TransitionExecution awaiting_plan_approval: %v", err)
	}
	if _, err := store.RecordApproval(proj, taskID, state.Approval{
		ID:          "app-plan-v1",
		Scope:       state.ApprovalScopePlan,
		Approver:    "human-alice",
		ActorType:   state.ActorHuman,
		PlanVersion: plan1.Version,
		PlanHash:    plan1.ContentHash,
		Decision:    state.DecisionApproved,
		Reason:      "initial approval",
	}); err != nil {
		t.Fatalf("RecordApproval v1: %v", err)
	}

	return store, rootDir, proj, taskID
}

func TestFeedbackControllerRejectsNonHumanActors(t *testing.T) {
	store, _, proj, taskID := setupFeedbackFixture(t)

	fc, err := NewFeedbackController(store)
	if err != nil {
		t.Fatalf("NewFeedbackController: %v", err)
	}

	cases := []struct {
		name      string
		actorType state.ActorType
	}{
		{name: "model", actorType: state.ActorModel},
		{name: "agent", actorType: state.ActorAgent},
		{name: "system", actorType: state.ActorSystem},
		{name: "empty", actorType: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fc.SubmitFeedback(proj, taskID, FeedbackRequest{
				Actor:     "bot-actor",
				ActorType: tc.actorType,
				Comment:   "auto-generated self-feedback",
			})
			if !errors.Is(err, ErrHumanFeedbackRequired) {
				t.Fatalf("expected ErrHumanFeedbackRequired, got %v", err)
			}
			if !errors.Is(err, state.ErrSelfApprovalForbidden) {
				t.Fatalf("expected wrapped state.ErrSelfApprovalForbidden, got %v", err)
			}
		})
	}

	task, err := store.GetTask(proj, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.CurrentPlanVersion != 1 {
		t.Fatalf("expected plan version to remain 1, got %d", task.CurrentPlanVersion)
	}
	if !task.HasValidPlanApproval() {
		t.Fatalf("expected original plan approval to remain valid after rejected non-human feedback")
	}
	if task.AcceptanceStatus != state.AcceptancePending {
		t.Fatalf("expected acceptance status to remain pending, got %q", task.AcceptanceStatus)
	}

	events, err := store.ListEvents(proj)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	rejectedCount := 0
	for _, ev := range events {
		if ev.Type == "feedback_rejected_non_human" && ev.TaskID == taskID {
			rejectedCount++
		}
	}
	if rejectedCount != len(cases) {
		t.Fatalf("expected %d feedback_rejected_non_human audit events, got %d", len(cases), rejectedCount)
	}
}

func TestFeedbackControllerAllowsTwoRoundsAndRejectsThird(t *testing.T) {
	if MaxCorrectionRounds != 2 {
		t.Fatalf("expected MaxCorrectionRounds == 2, got %d", MaxCorrectionRounds)
	}

	store, rootDir, proj, taskID := setupFeedbackFixture(t)

	fc, err := NewFeedbackController(store)
	if err != nil {
		t.Fatalf("NewFeedbackController: %v", err)
	}

	// Sanity check: plan v1 is approved initially.
	approved, err := store.HasValidPlanApproval(proj, taskID)
	if err != nil || !approved {
		t.Fatalf("expected initial plan v1 to be approved, approved=%v err=%v", approved, err)
	}

	// Round 1 human feedback -> allowed, records plan v2, invalidates v1 approval.
	res1, err := fc.SubmitFeedback(proj, taskID, FeedbackRequest{
		Actor:     "human-alice",
		ActorType: state.ActorHuman,
		Comment:   "Add edge-case validation for negative quantities",
	})
	if err != nil {
		t.Fatalf("SubmitFeedback round 1: %v", err)
	}
	if res1.CorrectionRound != 1 || res1.RemainingRounds != 1 {
		t.Fatalf("unexpected round 1 counters: round=%d remaining=%d", res1.CorrectionRound, res1.RemainingRounds)
	}
	if res1.PlanRevision.Version != 2 {
		t.Fatalf("expected plan version 2, got %d", res1.PlanRevision.Version)
	}
	if res1.AcceptanceStatus != state.AcceptanceChangesRequested {
		t.Fatalf("expected acceptance changes_requested, got %q", res1.AcceptanceStatus)
	}
	if !res1.PreviousPlanApproved {
		t.Fatalf("expected PreviousPlanApproved == true")
	}
	if res1.PlanApprovalValid {
		t.Fatalf("expected PlanApprovalValid == false after feedback invalidated old approval")
	}

	// Durable state MUST reflect invalidated plan approval and refuse execution until re-approved.
	approved, err = store.HasValidPlanApproval(proj, taskID)
	if err != nil {
		t.Fatalf("HasValidPlanApproval after round 1: %v", err)
	}
	if approved {
		t.Fatalf("expected plan approval to be invalidated after round 1 feedback")
	}
	if _, err := store.StartAttempt(proj, taskID, state.StartAttemptInput{
		AttemptID: "att-blocked",
		Actor:     "worker",
	}); !errors.Is(err, state.ErrApprovalRequired) {
		t.Fatalf("expected StartAttempt to fail with ErrApprovalRequired after feedback, got %v", err)
	}

	// Human re-approves plan v2.
	if _, err := store.RecordApproval(proj, taskID, state.Approval{
		ID:          "app-plan-v2",
		Scope:       state.ApprovalScopePlan,
		Approver:    "human-alice",
		ActorType:   state.ActorHuman,
		PlanVersion: res1.PlanRevision.Version,
		PlanHash:    res1.PlanRevision.ContentHash,
		Decision:    state.DecisionApproved,
		Reason:      "re-approved after round 1",
	}); err != nil {
		t.Fatalf("RecordApproval v2: %v", err)
	}

	// Round 2 human feedback -> allowed, records plan v3, invalidates v2 approval.
	res2, err := fc.SubmitFeedback(proj, taskID, FeedbackRequest{
		Actor:              "human-bob",
		ActorType:          state.ActorHuman,
		Comment:            "Split helper function for readability",
		UpdatedPlanSummary: "Plan v3: add negative quantity check and split helper",
	})
	if err != nil {
		t.Fatalf("SubmitFeedback round 2: %v", err)
	}
	if res2.CorrectionRound != 2 || res2.RemainingRounds != 0 {
		t.Fatalf("unexpected round 2 counters: round=%d remaining=%d", res2.CorrectionRound, res2.RemainingRounds)
	}
	if res2.PlanRevision.Version != 3 {
		t.Fatalf("expected plan version 3, got %d", res2.PlanRevision.Version)
	}
	if res2.PlanRevision.Summary != "Plan v3: add negative quantity check and split helper" {
		t.Fatalf("expected custom updated plan summary, got %q", res2.PlanRevision.Summary)
	}
	if res2.PlanApprovalValid {
		t.Fatalf("expected PlanApprovalValid == false after round 2")
	}

	approved, err = store.HasValidPlanApproval(proj, taskID)
	if err != nil || approved {
		t.Fatalf("expected plan v2 approval to be invalidated after round 2, approved=%v err=%v", approved, err)
	}

	// Round 3 human feedback -> MUST be rejected with ErrCorrectionLimitExceeded!
	_, err = fc.SubmitFeedback(proj, taskID, FeedbackRequest{
		Actor:     "human-alice",
		ActorType: state.ActorHuman,
		Comment:   "One more round should fail",
	})
	if !errors.Is(err, ErrCorrectionLimitExceeded) {
		t.Fatalf("expected ErrCorrectionLimitExceeded on round 3, got %v", err)
	}

	// Verify durable plan count did not increment on rejected round 3.
	task, err := store.GetTask(proj, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.CurrentPlanVersion != 3 || len(task.Plans) != 3 {
		t.Fatalf("expected 3 plans after rejected round 3, got version=%d len=%d", task.CurrentPlanVersion, len(task.Plans))
	}

	// Verify durable audit events include two feedback_approved events.
	events, err := store.ListEvents(proj)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	approvedEvents := 0
	for _, ev := range events {
		if ev.Type == "feedback_approved" && ev.TaskID == taskID {
			approvedEvents++
		}
	}
	if approvedEvents != 2 {
		t.Fatalf("expected 2 feedback_approved audit events, got %d", approvedEvents)
	}

	// Simulate process restart with a fresh FileStore and FeedbackController on the same rootDir.
	reopenedStore, err := state.NewFileStore(rootDir)
	if err != nil {
		t.Fatalf("reopen FileStore: %v", err)
	}
	reopenedFC, err := NewFeedbackController(reopenedStore)
	if err != nil {
		t.Fatalf("reopen FeedbackController: %v", err)
	}
	rounds, err := reopenedFC.CorrectionRounds(proj, taskID)
	if err != nil {
		t.Fatalf("CorrectionRounds after restart: %v", err)
	}
	if rounds != 2 {
		t.Fatalf("expected durable CorrectionRounds == 2 after restart, got %d", rounds)
	}
	if _, err := reopenedFC.SubmitFeedback(proj, taskID, FeedbackRequest{
		Actor:     "human-alice",
		ActorType: state.ActorHuman,
		Comment:   "Round 3 after restart must still fail",
	}); !errors.Is(err, ErrCorrectionLimitExceeded) {
		t.Fatalf("expected ErrCorrectionLimitExceeded after restart, got %v", err)
	}
}

func TestFeedbackControllerRejectsStoppedCompletedAcceptedAndRunningTasks(t *testing.T) {
	t.Run("stopped", func(t *testing.T) {
		store, _, proj, taskID := setupFeedbackFixture(t)
		if _, err := store.TransitionExecution(proj, taskID, state.ExecutionStopped, "user stopped", "human-alice"); err != nil {
			t.Fatalf("TransitionExecution stopped: %v", err)
		}
		fc, err := NewFeedbackController(store)
		if err != nil {
			t.Fatalf("NewFeedbackController: %v", err)
		}
		_, err = fc.SubmitFeedback(proj, taskID, FeedbackRequest{
			Actor:     "human-alice",
			ActorType: state.ActorHuman,
			Comment:   "change after stop",
		})
		if !errors.Is(err, ErrTaskStopped) {
			t.Fatalf("expected ErrTaskStopped, got %v", err)
		}
		if !errors.Is(err, ErrInvalidTaskState) {
			t.Fatalf("expected ErrInvalidTaskState, got %v", err)
		}
	})

	t.Run("completed", func(t *testing.T) {
		store, _, proj, taskID := setupFeedbackFixture(t)
		if _, err := store.StartAttempt(proj, taskID, state.StartAttemptInput{AttemptID: "att-1", Actor: "worker"}); err != nil {
			t.Fatalf("StartAttempt: %v", err)
		}
		if _, err := store.TransitionExecution(proj, taskID, state.ExecutionCompleted, "done", "worker"); err != nil {
			t.Fatalf("TransitionExecution completed: %v", err)
		}
		fc, err := NewFeedbackController(store)
		if err != nil {
			t.Fatalf("NewFeedbackController: %v", err)
		}
		_, err = fc.SubmitFeedback(proj, taskID, FeedbackRequest{
			Actor:     "human-alice",
			ActorType: state.ActorHuman,
			Comment:   "change after completion",
		})
		if !errors.Is(err, ErrInvalidTaskState) {
			t.Fatalf("expected ErrInvalidTaskState, got %v", err)
		}
	})

	t.Run("accepted", func(t *testing.T) {
		store, _, proj, taskID := setupFeedbackFixture(t)
		if _, err := store.UpdateAcceptanceStatus(proj, taskID, state.AcceptanceAccepted, "human-alice"); err != nil {
			t.Fatalf("UpdateAcceptanceStatus accepted: %v", err)
		}
		fc, err := NewFeedbackController(store)
		if err != nil {
			t.Fatalf("NewFeedbackController: %v", err)
		}
		_, err = fc.SubmitFeedback(proj, taskID, FeedbackRequest{
			Actor:     "human-alice",
			ActorType: state.ActorHuman,
			Comment:   "change after acceptance",
		})
		if !errors.Is(err, ErrInvalidTaskState) {
			t.Fatalf("expected ErrInvalidTaskState, got %v", err)
		}
	})

	t.Run("running", func(t *testing.T) {
		store, _, proj, taskID := setupFeedbackFixture(t)
		if _, err := store.StartAttempt(proj, taskID, state.StartAttemptInput{AttemptID: "att-1", Actor: "worker"}); err != nil {
			t.Fatalf("StartAttempt: %v", err)
		}
		fc, err := NewFeedbackController(store)
		if err != nil {
			t.Fatalf("NewFeedbackController: %v", err)
		}
		_, err = fc.SubmitFeedback(proj, taskID, FeedbackRequest{
			Actor:     "human-alice",
			ActorType: state.ActorHuman,
			Comment:   "change while running",
		})
		if !errors.Is(err, ErrInvalidTaskState) {
			t.Fatalf("expected ErrInvalidTaskState, got %v", err)
		}
	})

	t.Run("stop_latch_guard", func(t *testing.T) {
		store, _, proj, taskID := setupFeedbackFixture(t)
		fc, err := NewFeedbackController(store, WithStopGuard(func(state.ProjectID, state.TaskID) error {
			return ErrTaskStopped
		}))
		if err != nil {
			t.Fatalf("NewFeedbackController: %v", err)
		}
		_, err = fc.SubmitFeedback(proj, taskID, FeedbackRequest{
			Actor:     "human-alice",
			ActorType: state.ActorHuman,
			Comment:   "blocked by stop latch",
		})
		if !errors.Is(err, ErrTaskStopped) {
			t.Fatalf("expected ErrTaskStopped, got %v", err)
		}
	})
}

func TestFeedbackControllerValidationErrors(t *testing.T) {
	if _, err := NewFeedbackController(nil); err == nil {
		t.Fatalf("expected error for nil FileStore")
	}

	store, _, proj, taskID := setupFeedbackFixture(t)
	fc, err := NewFeedbackController(store)
	if err != nil {
		t.Fatalf("NewFeedbackController: %v", err)
	}

	if _, err := fc.SubmitFeedback("", taskID, FeedbackRequest{Actor: "human", ActorType: state.ActorHuman, Comment: "x"}); !errors.Is(err, state.ErrInvalidID) {
		t.Fatalf("expected state.ErrInvalidID for empty projectID, got %v", err)
	}
	if _, err := fc.SubmitFeedback(proj, "../bad", FeedbackRequest{Actor: "human", ActorType: state.ActorHuman, Comment: "x"}); !errors.Is(err, state.ErrInvalidID) {
		t.Fatalf("expected state.ErrInvalidID for invalid taskID, got %v", err)
	}
	if _, err := fc.SubmitFeedback(proj, taskID, FeedbackRequest{Actor: "   ", ActorType: state.ActorHuman, Comment: "x"}); !errors.Is(err, ErrInvalidFeedback) {
		t.Fatalf("expected ErrInvalidFeedback for empty actor, got %v", err)
	}
	if _, err := fc.SubmitFeedback(proj, taskID, FeedbackRequest{Actor: "human", ActorType: state.ActorHuman, Comment: "   "}); !errors.Is(err, ErrInvalidFeedback) {
		t.Fatalf("expected ErrInvalidFeedback for empty comment, got %v", err)
	}
	if _, err := fc.SubmitFeedback(proj, "missing-task", FeedbackRequest{Actor: "human", ActorType: state.ActorHuman, Comment: "x"}); !errors.Is(err, state.ErrTaskNotFound) {
		t.Fatalf("expected state.ErrTaskNotFound, got %v", err)
	}
	if _, err := fc.CorrectionRounds("", taskID); !errors.Is(err, state.ErrInvalidID) {
		t.Fatalf("expected state.ErrInvalidID for empty projectID in CorrectionRounds, got %v", err)
	}
	if _, err := fc.CorrectionRounds(proj, "../bad"); !errors.Is(err, state.ErrInvalidID) {
		t.Fatalf("expected state.ErrInvalidID for invalid taskID in CorrectionRounds, got %v", err)
	}
}

func TestFeedbackControllerOptionsAndNoPriorPlan(t *testing.T) {
	rootDir := filepath.Join(t.TempDir(), "state")
	fixedTime := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	store, err := state.NewFileStore(rootDir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	proj := state.ProjectID("proj-opt")
	taskID := state.TaskID("task-no-plan")
	if _, err := store.CreateTask(state.Task{
		ID:        taskID,
		ProjectID: proj,
		Title:     "Task without initial plan",
	}, "human-alice"); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	fc, err := NewFeedbackController(
		store,
		WithFeedbackClock(func() time.Time { return fixedTime }),
		WithMaxCorrectionRounds(1),
	)
	if err != nil {
		t.Fatalf("NewFeedbackController: %v", err)
	}

	res, err := fc.SubmitFeedback(proj, taskID, FeedbackRequest{
		Actor:     "human-alice",
		ActorType: state.ActorHuman,
		Comment:   "Start with strict validation",
	})
	if err != nil {
		t.Fatalf("SubmitFeedback round 1: %v", err)
	}
	if res.PlanRevision.Version != 1 || !res.PlanRevision.CreatedAt.Equal(fixedTime) {
		t.Fatalf("unexpected plan revision: %+v", res.PlanRevision)
	}
	if res.PreviousPlanApproved || res.PlanApprovalValid {
		t.Fatalf("expected no prior or current plan approval")
	}
	if _, err := fc.SubmitFeedback(proj, taskID, FeedbackRequest{
		Actor:     "human-alice",
		ActorType: state.ActorHuman,
		Comment:   "Exceeds custom cap of 1",
	}); !errors.Is(err, ErrCorrectionLimitExceeded) {
		t.Fatalf("expected ErrCorrectionLimitExceeded with custom cap 1, got %v", err)
	}
}
