package state

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestValidateID(t *testing.T) {
	valid := []string{
		"p",
		"proj-1",
		"SMA-163",
		"task_001",
		"att.2026-12-15",
		"A1_b2-c3.d4",
		strings.Repeat("a", 128),
	}
	for _, id := range valid {
		if err := ValidateID(id); err != nil {
			t.Errorf("ValidateID(%q) unexpected error: %v", id, err)
		}
	}

	invalid := []struct {
		name string
		id   string
	}{
		{"empty", ""},
		{"spaces only", "   "},
		{"leading space", " proj-1"},
		{"trailing space", "proj-1 "},
		{"internal space", "proj 1"},
		{"dot", "."},
		{"dotdot", ".."},
		{"leading dot", ".env"},
		{"leading dash", "-rf"},
		{"path traversal prefix", "../etc"},
		{"path traversal middle", "a/../b"},
		{"double dot inside", "a..b"},
		{"forward slash", "proj/task"},
		{"backslash", `proj\task`},
		{"absolute path", "/tmp/x"},
		{"null byte", "proj\x001"},
		{"newline", "proj\n1"},
		{"carriage return", "proj\r1"},
		{"tab", "proj\t1"},
		{"del char", "proj\x7f1"},
		{"non-ascii", "proyécto"},
		{"shell metachar", "proj;rm"},
		{"too long", strings.Repeat("a", 129)},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateID(tc.id)
			if err == nil {
				t.Fatalf("ValidateID(%q) expected error, got nil", tc.id)
			}
			if !errors.Is(err, ErrInvalidID) {
				t.Fatalf("ValidateID(%q) error = %v, want ErrInvalidID", tc.id, err)
			}
		})
	}
}

func TestTypedIDsValidate(t *testing.T) {
	if err := ProjectID("proj-1").Validate(); err != nil {
		t.Fatalf("ProjectID valid failed: %v", err)
	}
	if err := TaskID("task-1").Validate(); err != nil {
		t.Fatalf("TaskID valid failed: %v", err)
	}
	if err := AttemptID("att-1").Validate(); err != nil {
		t.Fatalf("AttemptID valid failed: %v", err)
	}
	if err := ApprovalID("app-1").Validate(); err != nil {
		t.Fatalf("ApprovalID valid failed: %v", err)
	}
	if err := ArtifactID("art-1").Validate(); err != nil {
		t.Fatalf("ArtifactID valid failed: %v", err)
	}

	if !errors.Is(ProjectID("../escape").Validate(), ErrInvalidID) {
		t.Fatal("ProjectID should reject path traversal")
	}
	if !errors.Is(TaskID("a/b").Validate(), ErrInvalidID) {
		t.Fatal("TaskID should reject slash")
	}
	if !errors.Is(AttemptID("").Validate(), ErrInvalidID) {
		t.Fatal("AttemptID should reject empty")
	}
	if !errors.Is(ApprovalID("app\x00").Validate(), ErrInvalidID) {
		t.Fatal("ApprovalID should reject control char")
	}
	if !errors.Is(ArtifactID(`a\b`).Validate(), ErrInvalidID) {
		t.Fatal("ArtifactID should reject backslash")
	}
}

func TestStatusValidation(t *testing.T) {
	execStatuses := []ExecutionStatus{
		ExecutionQueued,
		ExecutionPlanning,
		ExecutionAwaitingPlanApproval,
		ExecutionRunning,
		ExecutionCompleted,
		ExecutionFailed,
		ExecutionInterrupted,
		ExecutionUnknown,
		ExecutionStopped,
	}
	for _, s := range execStatuses {
		if !s.Valid() {
			t.Errorf("ExecutionStatus %q should be valid", s)
		}
	}
	if ExecutionStatus("").Valid() || ExecutionStatus("passed").Valid() || ExecutionStatus("accepted").Valid() {
		t.Error("invalid ExecutionStatus reported as valid")
	}

	ciStatuses := []CIStatus{CINotRun, CIPending, CIPassed, CIFailed, CIError}
	for _, s := range ciStatuses {
		if !s.Valid() {
			t.Errorf("CIStatus %q should be valid", s)
		}
	}
	if CIStatus("").Valid() || CIStatus("running").Valid() || CIStatus("accepted").Valid() {
		t.Error("invalid CIStatus reported as valid")
	}

	accStatuses := []AcceptanceStatus{
		AcceptancePending,
		AcceptanceChangesRequested,
		AcceptanceAccepted,
		AcceptanceRejected,
	}
	for _, s := range accStatuses {
		if !s.Valid() {
			t.Errorf("AcceptanceStatus %q should be valid", s)
		}
	}
	if AcceptanceStatus("").Valid() || AcceptanceStatus("completed").Valid() || AcceptanceStatus("passed").Valid() {
		t.Error("invalid AcceptanceStatus reported as valid")
	}
}

func TestExecutionTransitions(t *testing.T) {
	allowed := []struct {
		from ExecutionStatus
		to   ExecutionStatus
	}{
		// Normal plan-gated lifecycle
		{ExecutionQueued, ExecutionPlanning},
		{ExecutionQueued, ExecutionFailed},
		{ExecutionQueued, ExecutionStopped},
		{ExecutionPlanning, ExecutionAwaitingPlanApproval},
		{ExecutionPlanning, ExecutionFailed},
		{ExecutionPlanning, ExecutionInterrupted},
		{ExecutionPlanning, ExecutionUnknown},
		{ExecutionPlanning, ExecutionStopped},
		{ExecutionAwaitingPlanApproval, ExecutionRunning},
		{ExecutionAwaitingPlanApproval, ExecutionPlanning},
		{ExecutionAwaitingPlanApproval, ExecutionFailed},
		{ExecutionAwaitingPlanApproval, ExecutionStopped},
		// Running outcomes
		{ExecutionRunning, ExecutionCompleted},
		{ExecutionRunning, ExecutionFailed},
		{ExecutionRunning, ExecutionInterrupted},
		{ExecutionRunning, ExecutionUnknown},
		{ExecutionRunning, ExecutionStopped},
		// Reconciliation from interrupted / unknown
		{ExecutionInterrupted, ExecutionQueued},
		{ExecutionInterrupted, ExecutionRunning},
		{ExecutionInterrupted, ExecutionFailed},
		{ExecutionInterrupted, ExecutionStopped},
		{ExecutionUnknown, ExecutionQueued},
		{ExecutionUnknown, ExecutionRunning},
		{ExecutionUnknown, ExecutionFailed},
		{ExecutionUnknown, ExecutionStopped},
		// Re-queueing after failure or stop
		{ExecutionFailed, ExecutionQueued},
		{ExecutionStopped, ExecutionQueued},
	}

	for _, tc := range allowed {
		if !CanTransitionExecution(tc.from, tc.to) {
			t.Errorf("CanTransitionExecution(%q, %q) = false, want true", tc.from, tc.to)
		}
		if err := ValidateExecutionTransition(tc.from, tc.to); err != nil {
			t.Errorf("ValidateExecutionTransition(%q, %q) unexpected error: %v", tc.from, tc.to, err)
		}
	}

	forbidden := []struct {
		name string
		from ExecutionStatus
		to   ExecutionStatus
	}{
		{"queued cannot jump directly to running", ExecutionQueued, ExecutionRunning},
		{"queued cannot jump to awaiting_plan_approval", ExecutionQueued, ExecutionAwaitingPlanApproval},
		{"queued cannot jump to completed", ExecutionQueued, ExecutionCompleted},
		{"planning cannot jump directly to running", ExecutionPlanning, ExecutionRunning},
		{"planning cannot jump to completed", ExecutionPlanning, ExecutionCompleted},
		{"awaiting_plan_approval cannot jump to completed", ExecutionAwaitingPlanApproval, ExecutionCompleted},
		{"interrupted cannot silently complete", ExecutionInterrupted, ExecutionCompleted},
		{"unknown cannot silently complete", ExecutionUnknown, ExecutionCompleted},
		{"completed is terminal to queued", ExecutionCompleted, ExecutionQueued},
		{"completed is terminal to running", ExecutionCompleted, ExecutionRunning},
		{"completed is terminal to failed", ExecutionCompleted, ExecutionFailed},
		{"failed cannot jump to running", ExecutionFailed, ExecutionRunning},
		{"failed cannot jump to completed", ExecutionFailed, ExecutionCompleted},
		{"stopped cannot jump to running", ExecutionStopped, ExecutionRunning},
		{"stopped cannot jump to completed", ExecutionStopped, ExecutionCompleted},
		{"self-transition running->running", ExecutionRunning, ExecutionRunning},
		{"self-transition queued->queued", ExecutionQueued, ExecutionQueued},
	}

	for _, tc := range forbidden {
		t.Run(tc.name, func(t *testing.T) {
			if CanTransitionExecution(tc.from, tc.to) {
				t.Fatalf("CanTransitionExecution(%q, %q) = true, want false", tc.from, tc.to)
			}
			err := ValidateExecutionTransition(tc.from, tc.to)
			if !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("ValidateExecutionTransition(%q, %q) = %v, want ErrInvalidTransition", tc.from, tc.to, err)
			}
		})
	}

	if err := ValidateExecutionTransition(ExecutionStatus("bogus"), ExecutionRunning); !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("expected ErrInvalidStatus for bogus from, got %v", err)
	}
	if err := ValidateExecutionTransition(ExecutionRunning, ExecutionStatus("bogus")); !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("expected ErrInvalidStatus for bogus to, got %v", err)
	}
}

func TestApprovalValidationRejectsNonHumanSelfApproval(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)

	nonHumans := []ActorType{ActorModel, ActorAgent, ActorSystem, "", ActorType("bot")}
	for _, actor := range nonHumans {
		app := Approval{
			ID:          "app-1",
			Scope:       ApprovalScopePlan,
			Approver:    "gpt-5",
			ActorType:   actor,
			PlanVersion: 1,
			PlanHash:    ComputeSHA256([]byte("plan v1")),
			Decision:    DecisionApproved,
			CreatedAt:   now,
		}
		err := app.Validate()
		if !errors.Is(err, ErrSelfApprovalForbidden) {
			t.Errorf("ActorType %q: err = %v, want ErrSelfApprovalForbidden", actor, err)
		}
	}

	validPlan := Approval{
		ID:          "app-plan-1",
		Scope:       ApprovalScopePlan,
		Approver:    "seto",
		ActorType:   ActorHuman,
		PlanVersion: 1,
		PlanHash:    ComputeSHA256([]byte("plan v1")),
		Decision:    DecisionApproved,
		Reason:      "looks safe",
		CreatedAt:   now,
	}
	if err := validPlan.Validate(); err != nil {
		t.Fatalf("valid plan approval failed: %v", err)
	}

	validPublish := Approval{
		ID:        "app-pub-1",
		Scope:     ApprovalScopePublish,
		Approver:  "seto",
		ActorType: ActorHuman,
		TargetSHA: "abc1234",
		Decision:  DecisionApproved,
		CreatedAt: now,
	}
	if err := validPublish.Validate(); err != nil {
		t.Fatalf("valid publish approval failed: %v", err)
	}

	missingPlanHash := validPlan
	missingPlanHash.PlanHash = ""
	if !errors.Is(missingPlanHash.Validate(), ErrInvalidApproval) {
		t.Fatal("expected ErrInvalidApproval when plan approval lacks PlanHash")
	}

	missingTargetSHA := validPublish
	missingTargetSHA.TargetSHA = ""
	if !errors.Is(missingTargetSHA.Validate(), ErrInvalidApproval) {
		t.Fatal("expected ErrInvalidApproval when publish approval lacks TargetSHA")
	}
}

func TestArtifactValidation(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)
	validHash := ComputeSHA256([]byte("artifact body"))

	good := Artifact{
		ID:        "art-1",
		Kind:      "diff",
		Path:      "artifacts/attempt-1.diff",
		SHA256:    validHash,
		SizeBytes: 128,
		Redacted:  true,
		CreatedAt: now,
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid artifact failed: %v", err)
	}

	badPaths := []string{"", "/etc/passwd", "../secret.txt", "a/../b", `a\b`, "bad\x00path"}
	for _, p := range badPaths {
		bad := good
		bad.Path = p
		if err := bad.Validate(); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("Artifact.Path=%q: err=%v, want ErrInvalidRecord", p, err)
		}
	}

	badHash := good
	badHash.SHA256 = "not-a-sha256"
	if err := badHash.Validate(); !errors.Is(err, ErrInvalidRecord) {
		t.Errorf("bad SHA256: err=%v, want ErrInvalidRecord", err)
	}

	negSize := good
	negSize.SizeBytes = -1
	if err := negSize.Validate(); !errors.Is(err, ErrInvalidRecord) {
		t.Errorf("negative SizeBytes: err=%v, want ErrInvalidRecord", err)
	}
}

func TestDomainRecordsJSONRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 30, 0, 0, time.UTC)
	finished := now.Add(5 * time.Minute)
	planHash := ComputeSHA256([]byte("step 1: edit types"))
	artHash := ComputeSHA256([]byte("diff content"))

	task := Task{
		ID:                 "SMA-163",
		ProjectID:          "fragua",
		Title:              "Durable local state",
		Description:        "Implement state types, leases, and atomic file store",
		ExecutionStatus:    ExecutionRunning,
		CIStatus:           CIPending,
		AcceptanceStatus:   AcceptancePending,
		BaseSHA:            "1111111",
		DiffSHA:            "2222222",
		HeadSHA:            "3333333",
		CurrentPlanVersion: 1,
		Plans: []PlanRevision{
			{Version: 1, Summary: "step 1: edit types", ContentHash: planHash, CreatedAt: now},
		},
		Approvals: []Approval{
			{
				ID:          "app-1",
				Scope:       ApprovalScopePlan,
				Approver:    "seto",
				ActorType:   ActorHuman,
				PlanVersion: 1,
				PlanHash:    planHash,
				Decision:    DecisionApproved,
				Reason:      "ok",
				CreatedAt:   now,
			},
		},
		Attempts: []Attempt{
			{
				ID:              "att-1",
				Number:          1,
				ExecutionStatus: ExecutionInterrupted,
				CIStatus:        CINotRun,
				BaseSHA:         "1111111",
				DiffSHA:         "2222222",
				HeadSHA:         "3333333",
				PlanVersion:     1,
				PlanHash:        planHash,
				StartedAt:       now,
				FinishedAt:      &finished,
				UncertainOps: []UncertainOperation{
					{
						ID:        "op-1",
						Kind:      "git_push",
						Intent:    "push branch to origin",
						StartedAt: now,
						Outcome:   OutcomeUnknown,
						Notes:     "connection dropped mid-push",
					},
				},
			},
		},
		Artifacts: []Artifact{
			{
				ID:        "art-1",
				Kind:      "diff",
				Path:      "diffs/att-1.patch",
				SHA256:    artHash,
				SizeBytes: 42,
				Redacted:  true,
				CreatedAt: now,
			},
		},
		CreatedAt: now,
		UpdatedAt: finished,
	}

	raw, err := json.Marshal(task)
	if err != nil {
		t.Fatalf("json.Marshal(task) failed: %v", err)
	}
	var got Task
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("json.Unmarshal(task) failed: %v", err)
	}

	if got.ID != task.ID || got.ProjectID != task.ProjectID || got.ExecutionStatus != task.ExecutionStatus ||
		got.CIStatus != task.CIStatus || got.AcceptanceStatus != task.AcceptanceStatus ||
		len(got.Plans) != 1 || len(got.Approvals) != 1 || len(got.Attempts) != 1 || len(got.Artifacts) != 1 ||
		len(got.Attempts[0].UncertainOps) != 1 || got.Attempts[0].UncertainOps[0].Outcome != OutcomeUnknown {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", got, task)
	}
}

func TestPlanRevisionAndUncertainOpValidation(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)

	goodPlan := PlanRevision{
		Version:     1,
		Summary:     "Add durable store",
		ContentHash: ComputeSHA256([]byte("Add durable store")),
		CreatedAt:   now,
	}
	if err := goodPlan.Validate(); err != nil {
		t.Fatalf("goodPlan.Validate() failed: %v", err)
	}

	for _, bad := range []PlanRevision{
		{Version: 0, Summary: "x", ContentHash: "h"},
		{Version: 1, Summary: " ", ContentHash: "h"},
		{Version: 1, Summary: "x", ContentHash: ""},
	} {
		if err := bad.Validate(); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("bad plan %+v: err = %v, want ErrInvalidRecord", bad, err)
		}
	}

	goodOp := UncertainOperation{
		ID:        "op-1",
		Kind:      "git_push",
		Intent:    "push commit",
		StartedAt: now,
		Outcome:   OutcomeUnknown,
	}
	if err := goodOp.Validate(); err != nil {
		t.Fatalf("goodOp.Validate() failed: %v", err)
	}

	for _, bad := range []UncertainOperation{
		{ID: "../bad", Kind: "git_push", Intent: "x", Outcome: OutcomeUnknown},
		{ID: "op-1", Kind: "", Intent: "x", Outcome: OutcomeUnknown},
		{ID: "op-1", Kind: "git_push", Intent: "", Outcome: OutcomeUnknown},
		{ID: "op-1", Kind: "git_push", Intent: "x", Outcome: UncertainOutcome("maybe")},
	} {
		if err := bad.Validate(); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("bad uncertain op %+v: err = %v, want ErrInvalidRecord", bad, err)
		}
	}

	att := Attempt{
		ID:           "att-1",
		UncertainOps: []UncertainOperation{goodOp},
	}
	if !att.HasUnresolvedUncertainOps() {
		t.Fatal("expected HasUnresolvedUncertainOps() == true")
	}
	att.UncertainOps[0].Outcome = OutcomeConfirmedApplied
	if att.HasUnresolvedUncertainOps() {
		t.Fatal("expected HasUnresolvedUncertainOps() == false after confirmation")
	}
}

func TestTaskApprovalHelpers(t *testing.T) {
	planHash := ComputeSHA256([]byte("v1"))
	task := Task{
		ID:        "task-1",
		ProjectID: "proj-1",
	}
	if task.HasValidPlanApproval() {
		t.Fatal("task without plan should not have valid plan approval")
	}
	if task.HasValidPublishApproval() {
		t.Fatal("task without SHAs should not have valid publish approval")
	}

	task.CurrentPlanVersion = 1
	task.Plans = []PlanRevision{{Version: 1, Summary: "v1", ContentHash: planHash}}
	task.Approvals = []Approval{
		{
			ID:          "app-1",
			Scope:       ApprovalScopePlan,
			Approver:    "seto",
			ActorType:   ActorHuman,
			PlanVersion: 1,
			PlanHash:    planHash,
			Decision:    DecisionApproved,
		},
	}
	if !task.HasValidPlanApproval() {
		t.Fatal("expected valid plan approval")
	}

	// Recording a newer plan version invalidates previous plan approval.
	task.CurrentPlanVersion = 2
	task.Plans = append(task.Plans, PlanRevision{Version: 2, Summary: "v2", ContentHash: ComputeSHA256([]byte("v2"))})
	if task.HasValidPlanApproval() {
		t.Fatal("plan revision bump must invalidate previous plan approval")
	}

	// Publish approval binds to DiffSHA and HeadSHA.
	task.DiffSHA = "diff-1"
	task.HeadSHA = "head-1"
	task.Approvals = append(task.Approvals, Approval{
		ID:           "app-pub-1",
		Scope:        ApprovalScopePublish,
		Approver:     "seto",
		ActorType:    ActorHuman,
		TargetSHA:    "head-1",
		BoundDiffSHA: "diff-1",
		BoundHeadSHA: "head-1",
		Decision:     DecisionApproved,
	})
	if !task.HasValidPublishApproval() {
		t.Fatal("expected valid publish approval")
	}
	task.DiffSHA = "diff-2"
	if task.HasValidPublishApproval() {
		t.Fatal("changing DiffSHA must invalidate publish approval")
	}
	task.DiffSHA = "diff-1"
	task.HeadSHA = "head-2"
	if task.HasValidPublishApproval() {
		t.Fatal("changing HeadSHA must invalidate publish approval")
	}
}

