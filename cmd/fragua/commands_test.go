package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/api"
	"github.com/g-latam/fragua/internal/control"
	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/recovery"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
)

const testBearerToken = "fragua-test-bearer-token-0123456789abcdef"

func fixedClock(t time.Time) func() time.Time {
	cur := t.UTC()
	return func() time.Time { return cur }
}

func newTestApp(env map[string]string, serveFn func(string, http.Handler) error) *cliApp {
	app := newCLIApp()
	app.now = fixedClock(time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC))
	app.getenv = func(key string) string {
		if env == nil {
			return ""
		}
		return env[key]
	}
	if serveFn != nil {
		app.serveFn = serveFn
	}
	return app
}

type fakeProcessInspector struct {
	alive      map[int]bool
	terminated []int
	termErr    error
}

func (f *fakeProcessInspector) IsProcessAlive(_ context.Context, pid int) (bool, error) {
	return f.alive[pid], nil
}

func (f *fakeProcessInspector) TerminateProcess(_ context.Context, pid int) error {
	if f.termErr != nil {
		return f.termErr
	}
	f.terminated = append(f.terminated, pid)
	f.alive[pid] = false
	return nil
}

func TestHelpListsAllCommands(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"--help"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	out := stdout.String()
	for _, cmd := range []string{"version", "help", "doctor", "task", "plan", "approve", "reconcile", "stop", "report", "serve"} {
		if !strings.Contains(out, cmd) {
			t.Errorf("help output missing command %q:\n%s", cmd, out)
		}
	}
}

func TestDoctorCommand(t *testing.T) {
	realManifest := filepath.Join("..", "..", "infra", "lima", "factory.yaml")
	realFactoryctl := filepath.Join("..", "..", "infra", "lima", "factoryctl")

	t.Run("passes against repo manifest and executable factoryctl", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"doctor", "--manifest", realManifest, "--factoryctl", realFactoryctl}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "PASS") {
			t.Errorf("expected PASS check lines in stdout, got %q", stdout.String())
		}
		if !strings.Contains(stdout.String(), "lima-manifest") || !strings.Contains(stdout.String(), "factoryctl") {
			t.Errorf("expected both check names in stdout, got %q", stdout.String())
		}
	})

	t.Run("fails on invalid lima manifest", func(t *testing.T) {
		tmp := t.TempDir()
		badManifest := filepath.Join(tmp, "bad.yaml")
		if err := os.WriteFile(badManifest, []byte("vmType: qemu\ncpus: 16\n"), 0o600); err != nil {
			t.Fatalf("write bad manifest: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := run([]string{"doctor", "--manifest", badManifest, "--factoryctl", realFactoryctl}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "FAIL") {
			t.Errorf("expected FAIL line in stdout, got %q", stdout.String())
		}
	})

	t.Run("fails when factoryctl is non-executable or missing", func(t *testing.T) {
		tmp := t.TempDir()
		nonExec := filepath.Join(tmp, "factoryctl")
		if err := os.WriteFile(nonExec, []byte("#!/bin/sh\necho hi\n"), 0o644); err != nil {
			t.Fatalf("write non-exec file: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := run([]string{"doctor", "--manifest", realManifest, "--factoryctl", nonExec}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "FAIL") || !strings.Contains(stdout.String(), "executable") {
			t.Errorf("expected executable failure message, got %q", stdout.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = run([]string{"doctor", "--manifest", realManifest, "--factoryctl", filepath.Join(tmp, "missing")}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("missing factoryctl exit code = %d, want 1", code)
		}

		stdout.Reset()
		stderr.Reset()
		code = run([]string{"doctor", "--manifest", realManifest, "--factoryctl", tmp}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("directory factoryctl exit code = %d, want 1", code)
		}
	})

	t.Run("rejects unknown flag with exit 2", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"doctor", "--bogus"}, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		if stderr.Len() == 0 {
			t.Error("expected flag error on stderr")
		}
	})
}

func TestTaskCommands(t *testing.T) {
	stateDir := t.TempDir()
	app := newTestApp(nil, nil)

	t.Run("create, list, and show task in JSON and text", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"task", "create",
			"--state-dir", stateDir,
			"--project", "proj-a",
			"--id", "task-1",
			"--title", "Implement orchestrator",
			"--budget-usd", "12.50",
			"--json",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("task create exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}

		var created struct {
			ID              state.TaskID          `json:"id"`
			ProjectID       state.ProjectID       `json:"project_id"`
			Title           string                `json:"title"`
			ExecutionStatus state.ExecutionStatus `json:"execution_status"`
			BudgetUSD       float64               `json:"budget_usd"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &created); err != nil {
			t.Fatalf("decode task create json: %v (raw=%q)", err, stdout.String())
		}
		if created.ID != "task-1" || created.ProjectID != "proj-a" || created.ExecutionStatus != state.ExecutionQueued {
			t.Fatalf("unexpected created task: %+v", created)
		}
		if created.BudgetUSD != 12.5 {
			t.Fatalf("budget_usd = %v, want 12.5", created.BudgetUSD)
		}

		// Create second task in a different project (text output).
		stdout.Reset()
		stderr.Reset()
		code = app.run([]string{
			"task", "create",
			"--state-dir", stateDir,
			"--project", "proj-b",
			"--id", "task-2",
			"--title", "Second project task",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("second task create exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "task-2") {
			t.Errorf("expected task-2 in text output, got %q", stdout.String())
		}

		// List filtered by project (JSON).
		stdout.Reset()
		stderr.Reset()
		code = app.run([]string{
			"task", "list",
			"--state-dir", stateDir,
			"--project", "proj-a",
			"--json",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("task list filtered exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		var listResp struct {
			ProjectID state.ProjectID `json:"project_id"`
			Tasks     []state.Task    `json:"tasks"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &listResp); err != nil {
			t.Fatalf("decode task list json: %v", err)
		}
		if len(listResp.Tasks) != 1 || listResp.Tasks[0].ID != "task-1" {
			t.Fatalf("expected only task-1, got %+v", listResp.Tasks)
		}

		// List across all projects (JSON).
		stdout.Reset()
		stderr.Reset()
		code = app.run([]string{
			"task", "list",
			"--state-dir", stateDir,
			"--json",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("task list all exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		var allResp struct {
			Tasks []state.Task `json:"tasks"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &allResp); err != nil {
			t.Fatalf("decode task list all json: %v", err)
		}
		if len(allResp.Tasks) != 2 {
			t.Fatalf("expected 2 tasks across projects, got %d", len(allResp.Tasks))
		}

		// List text output.
		stdout.Reset()
		stderr.Reset()
		code = app.run([]string{"task", "list", "--state-dir", stateDir}, &stdout, &stderr)
		if code != 0 || !strings.Contains(stdout.String(), "task-1") || !strings.Contains(stdout.String(), "task-2") {
			t.Fatalf("unexpected task list text output: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}

		// Acquire a lease and verify task show displays lease info WITHOUT leaking lease token.
		store, err := state.NewFileStore(stateDir, state.WithClock(app.now))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		lease, err := store.AcquireLease("proj-a", "task-1", "worker-1", 5*time.Minute)
		if err != nil {
			t.Fatalf("acquire lease: %v", err)
		}

		stdout.Reset()
		stderr.Reset()
		code = app.run([]string{
			"task", "show",
			"--state-dir", stateDir,
			"--project", "proj-a",
			"--id", "task-1",
			"--json",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("task show json exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if strings.Contains(stdout.String(), lease.Token) {
			t.Fatalf("task show JSON leaked raw lease token!")
		}
		var showResp struct {
			Task        state.Task `json:"task"`
			LeaseActive bool       `json:"lease_active"`
			Lease       *struct {
				Owner string `json:"owner"`
			} `json:"lease"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &showResp); err != nil {
			t.Fatalf("decode task show json: %v", err)
		}
		if showResp.Task.ID != "task-1" || !showResp.LeaseActive || showResp.Lease == nil || showResp.Lease.Owner != "worker-1" {
			t.Fatalf("unexpected task show payload: %+v", showResp)
		}

		// Text show also must not leak lease token.
		stdout.Reset()
		stderr.Reset()
		code = app.run([]string{
			"task", "show",
			"--state-dir", stateDir,
			"--project", "proj-a",
			"--id", "task-1",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("task show text exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if strings.Contains(stdout.String(), lease.Token) {
			t.Fatalf("task show text leaked raw lease token!")
		}
		if !strings.Contains(stdout.String(), "worker-1") || !strings.Contains(stdout.String(), "queued") {
			t.Errorf("expected lease owner and status in task show text, got %q", stdout.String())
		}
	})

	t.Run("task error paths", func(t *testing.T) {
		cases := [][]string{
			{"task"},
			{"task", "unknown"},
			{"task", "create", "--state-dir", stateDir},
			{"task", "create", "--state-dir", stateDir, "--project", "proj-a", "--id", "t-neg", "--title", "Bad", "--budget-usd", "-5"},
			{"task", "list"},
			{"task", "show", "--state-dir", stateDir, "--project", "proj-a"},
		}
		for _, args := range cases {
			var stdout, stderr bytes.Buffer
			code := app.run(args, &stdout, &stderr)
			if code != 2 {
				t.Errorf("args %v: exit code = %d, want 2 (stderr=%q)", args, code, stderr.String())
			}
		}

		// Nonexistent task returns exit 1.
		var stdout, stderr bytes.Buffer
		code := app.run([]string{"task", "show", "--state-dir", stateDir, "--project", "proj-a", "--id", "does-not-exist"}, &stdout, &stderr)
		if code != 1 {
			t.Errorf("nonexistent task show exit = %d, want 1", code)
		}
	})
}

func TestPlanAndApproveCommands(t *testing.T) {
	stateDir := t.TempDir()
	app := newTestApp(nil, nil)

	var stdout, stderr bytes.Buffer
	if code := app.run([]string{
		"task", "create",
		"--state-dir", stateDir,
		"--project", "proj-1",
		"--id", "task-plan",
		"--title", "Wire CLI",
	}, &stdout, &stderr); code != 0 {
		t.Fatalf("task create failed: %s", stderr.String())
	}

	// Record plan revision v1.
	stdout.Reset()
	stderr.Reset()
	code := app.run([]string{
		"plan", "record",
		"--state-dir", stateDir,
		"--project", "proj-1",
		"--task", "task-plan",
		"--summary", "Wire all CLI subcommands",
		"--files", "cmd/fragua/main.go, cmd/fragua/commands.go",
		"--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("plan record exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	var planOut struct {
		PlanVersion int      `json:"plan_version"`
		PlanHash    string   `json:"plan_hash"`
		Files       []string `json:"files"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &planOut); err != nil {
		t.Fatalf("decode plan record json: %v", err)
	}
	if planOut.PlanVersion != 1 || len(planOut.PlanHash) != 64 || len(planOut.Files) != 2 {
		t.Fatalf("unexpected plan record output: %+v", planOut)
	}

	// Reject plan approval with wrong hash.
	stdout.Reset()
	stderr.Reset()
	code = app.run([]string{
		"approve", "plan",
		"--state-dir", stateDir,
		"--project", "proj-1",
		"--task", "task-plan",
		"--version", "1",
		"--hash", "0000000000000000000000000000000000000000000000000000000000000000",
		"--by", "alice",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("wrong hash plan approval exit = %d, want 1", code)
	}

	// Approve plan v1 with exact version & hash.
	stdout.Reset()
	stderr.Reset()
	code = app.run([]string{
		"approve", "plan",
		"--state-dir", stateDir,
		"--project", "proj-1",
		"--task", "task-plan",
		"--version", "1",
		"--hash", planOut.PlanHash,
		"--by", "alice",
		"--note", "Looks clean",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("approve plan exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}

	// Verify human approval persisted in store.
	store, err := state.NewFileStore(stateDir, state.WithClock(app.now))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	validPlan, err := store.HasValidPlanApproval("proj-1", "task-plan")
	if err != nil || !validPlan {
		t.Fatalf("HasValidPlanApproval = %v, err = %v; want true", validPlan, err)
	}

	// Publish approval before SHAs exist must fail closed.
	stdout.Reset()
	stderr.Reset()
	code = app.run([]string{
		"approve", "publish",
		"--state-dir", stateDir,
		"--project", "proj-1",
		"--task", "task-plan",
		"--diff-sha", "diff111",
		"--head-sha", "head222",
		"--by", "alice",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("publish approval without task SHAs exit = %d, want 1", code)
	}

	// Record task SHAs and then approve publish with exact diff_sha and head_sha.
	if _, err := store.UpdateTaskSHAs("proj-1", "task-plan", "base000", "diff111", "head222", "worker"); err != nil {
		t.Fatalf("update task SHAs: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = app.run([]string{
		"approve", "publish",
		"--state-dir", stateDir,
		"--project", "proj-1",
		"--task", "task-plan",
		"--diff-sha", "diff111",
		"--head-sha", "head222",
		"--by", "alice",
		"--note", "Ready for PR",
		"--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("approve publish exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	var pubApp state.Approval
	if err := json.Unmarshal(stdout.Bytes(), &pubApp); err != nil {
		t.Fatalf("decode publish approval json: %v", err)
	}
	if pubApp.ActorType != state.ActorHuman || pubApp.BoundDiffSHA != "diff111" || pubApp.BoundHeadSHA != "head222" {
		t.Fatalf("unexpected publish approval: %+v", pubApp)
	}
	validPub, err := store.HasValidPublishApproval("proj-1", "task-plan")
	if err != nil || !validPub {
		t.Fatalf("HasValidPublishApproval = %v, err = %v; want true", validPub, err)
	}
}

func TestReconcileAndStopCommands(t *testing.T) {
	stateDir := t.TempDir()
	baseTime := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	now := baseTime
	clock := func() time.Time { return now }

	store, err := state.NewFileStore(stateDir, state.WithClock(clock))
	if err != nil {
		t.Fatalf("new file store: %v", err)
	}

	// Task 1: queued -> noop
	if _, err := store.CreateTask(state.Task{ID: "t-queued", ProjectID: "proj-rec", Title: "Queued"}, "op"); err != nil {
		t.Fatalf("create queued task: %v", err)
	}

	// Task 2: running with expired lease & valid plan approval -> safe_resume
	if _, err := store.CreateTask(state.Task{ID: "t-resume", ProjectID: "proj-rec", Title: "Resumable"}, "op"); err != nil {
		t.Fatalf("create resume task: %v", err)
	}
	if _, err := store.TransitionExecution("proj-rec", "t-resume", state.ExecutionPlanning, "plan", "op"); err != nil {
		t.Fatalf("transition planning: %v", err)
	}
	planHash := state.ComputeSHA256([]byte("plan"))
	if _, err := store.RecordPlan("proj-rec", "t-resume", state.PlanRevision{Summary: "plan", ContentHash: planHash}, "op"); err != nil {
		t.Fatalf("record plan: %v", err)
	}
	if _, err := store.TransitionExecution("proj-rec", "t-resume", state.ExecutionAwaitingPlanApproval, "await", "op"); err != nil {
		t.Fatalf("transition awaiting: %v", err)
	}
	if _, err := store.RecordApproval("proj-rec", "t-resume", state.Approval{
		ID:          "app-1",
		Scope:       state.ApprovalScopePlan,
		Approver:    "alice",
		ActorType:   state.ActorHuman,
		PlanVersion: 1,
		PlanHash:    planHash,
		Decision:    state.DecisionApproved,
	}); err != nil {
		t.Fatalf("record approval: %v", err)
	}
	if _, err := store.AcquireLease("proj-rec", "t-resume", "worker-1", 1*time.Minute); err != nil {
		t.Fatalf("acquire lease: %v", err)
	}
	if _, err := store.StartAttempt("proj-rec", "t-resume", state.StartAttemptInput{AttemptID: "att-1", Actor: "worker-1"}); err != nil {
		t.Fatalf("start attempt: %v", err)
	}

	// Task 3: running with unresolved uncertain op -> escalate_human
	if _, err := store.CreateTask(state.Task{ID: "t-escalate", ProjectID: "proj-rec", Title: "Uncertain"}, "op"); err != nil {
		t.Fatalf("create escalate task: %v", err)
	}
	if _, err := store.TransitionExecution("proj-rec", "t-escalate", state.ExecutionPlanning, "plan", "op"); err != nil {
		t.Fatalf("transition planning: %v", err)
	}
	if _, err := store.RecordPlan("proj-rec", "t-escalate", state.PlanRevision{Summary: "plan", ContentHash: planHash}, "op"); err != nil {
		t.Fatalf("record plan: %v", err)
	}
	if _, err := store.TransitionExecution("proj-rec", "t-escalate", state.ExecutionAwaitingPlanApproval, "await", "op"); err != nil {
		t.Fatalf("transition awaiting: %v", err)
	}
	if _, err := store.RecordApproval("proj-rec", "t-escalate", state.Approval{
		ID:          "app-2",
		Scope:       state.ApprovalScopePlan,
		Approver:    "alice",
		ActorType:   state.ActorHuman,
		PlanVersion: 1,
		PlanHash:    planHash,
		Decision:    state.DecisionApproved,
	}); err != nil {
		t.Fatalf("record approval: %v", err)
	}
	if _, err := store.StartAttempt("proj-rec", "t-escalate", state.StartAttemptInput{AttemptID: "att-2", Actor: "worker-1"}); err != nil {
		t.Fatalf("start attempt: %v", err)
	}
	if _, err := store.RecordUncertainOp("proj-rec", "t-escalate", "att-2", state.UncertainOperation{
		ID:      "op-push",
		Kind:    "git_push",
		Intent:  "push branch",
		Outcome: state.OutcomeUnknown,
	}, "worker-1"); err != nil {
		t.Fatalf("record uncertain op: %v", err)
	}

	// Advance clock past lease expiry.
	now = baseTime.Add(10 * time.Minute)
	app := newTestApp(nil, nil)
	app.now = clock
	app.processInspector = &fakeProcessInspector{alive: map[int]bool{}}

	var stdout, stderr bytes.Buffer
	code := app.run([]string{
		"reconcile",
		"--state-dir", stateDir,
		"--project", "proj-rec",
		"--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("reconcile exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}

	var recOut struct {
		ProjectID state.ProjectID             `json:"project_id"`
		Outcomes  []recovery.ReconcileOutcome `json:"outcomes"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &recOut); err != nil {
		t.Fatalf("decode reconcile json: %v", err)
	}
	actions := map[state.TaskID]recovery.ReconcileAction{}
	for _, o := range recOut.Outcomes {
		actions[o.TaskID] = o.Action
	}
	if actions["t-queued"] != recovery.ActionNoop {
		t.Errorf("t-queued action = %q, want noop", actions["t-queued"])
	}
	if actions["t-resume"] != recovery.ActionSafeResume {
		t.Errorf("t-resume action = %q, want safe_resume", actions["t-resume"])
	}
	if actions["t-escalate"] != recovery.ActionEscalateHuman {
		t.Errorf("t-escalate action = %q, want escalate_human", actions["t-escalate"])
	}

	// Run stop on t-escalate (text and verify ExternalReverted=false).
	stdout.Reset()
	stderr.Reset()
	code = app.run([]string{
		"stop",
		"--state-dir", stateDir,
		"--project", "proj-rec",
		"--task", "t-escalate",
		"--by", "alice",
		"--reason", "operator halt",
		"--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("stop exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	var stopRep control.StopReport
	if err := json.Unmarshal(stdout.Bytes(), &stopRep); err != nil {
		t.Fatalf("decode stop json: %v", err)
	}
	if !stopRep.ConfirmedStopped || stopRep.ExternalReverted {
		t.Fatalf("unexpected stop report: confirmed=%v external_reverted=%v", stopRep.ConfirmedStopped, stopRep.ExternalReverted)
	}
	if stopRep.ExecutionStatus != state.ExecutionStopped {
		t.Fatalf("execution_status = %q, want stopped", stopRep.ExecutionStatus)
	}
	if len(stopRep.PotentiallyCompletedOps) != 1 || stopRep.PotentiallyCompletedOps[0].ID != "op-push" {
		t.Fatalf("expected unresolved op-push reported in stop report, got %+v", stopRep.PotentiallyCompletedOps)
	}

	// Text stop on t-queued must explicitly report external_reverted=false.
	stdout.Reset()
	stderr.Reset()
	code = app.run([]string{
		"stop",
		"--state-dir", stateDir,
		"--project", "proj-rec",
		"--task", "t-queued",
		"--by", "alice",
		"--reason", "cancel queued",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("stop text exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "external_reverted=false") {
		t.Errorf("expected explicit external_reverted=false in stop text output, got %q", stdout.String())
	}
}

func TestReportCommand(t *testing.T) {
	tmp := t.TempDir()
	ledgerPath := filepath.Join(tmp, "ledger.json")

	col := telemetry.NewCollector()
	if err := col.UpsertTask(telemetry.TaskRecord{
		TaskID:               "bench-1",
		Category:             telemetry.CategoryFeature,
		Attempts:             2,
		FailedAttempts:       1,
		Accepted:             true,
		CorrectionRounds:     1,
		InputTokens:          4000,
		OutputTokens:         1200,
		ModelCalls:           3,
		FailedModelCalls:     1,
		BaselineHumanMinutes: 90,
		BaselineSource:       telemetry.BaselineMeasured,
		Costs: telemetry.CostBreakdown{
			VariableModelUSD:   model.CostUSD(1.25),
			VariableCIInfraUSD: model.CostUSD(0.15),
			HumanActiveMinutes: 30,
			HumanReviewMinutes: 15,
		},
	}); err != nil {
		t.Fatalf("upsert telemetry task: %v", err)
	}
	if err := col.SaveJSON(ledgerPath); err != nil {
		t.Fatalf("save telemetry ledger: %v", err)
	}

	app := newTestApp(nil, nil)

	// Markdown report (default).
	var stdout, stderr bytes.Buffer
	code := app.run([]string{"report", "--ledger", ledgerPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("report markdown exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	md := stdout.String()
	if !strings.Contains(md, "# Fragua Economy & Telemetry Report") || !strings.Contains(md, "SMA-158") {
		t.Errorf("unexpected markdown report:\n%s", md)
	}

	// JSON report.
	stdout.Reset()
	stderr.Reset()
	code = app.run([]string{"report", "--ledger", ledgerPath, "--format", "json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("report json exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	var rep telemetry.EconomyReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("decode report json: %v", err)
	}
	if rep.TotalTasks != 1 || rep.AcceptedTasks != 1 || rep.FailedAttempts != 1 {
		t.Fatalf("unexpected report summary: %+v", rep)
	}

	// Invalid format -> exit 2.
	stdout.Reset()
	stderr.Reset()
	if code := app.run([]string{"report", "--ledger", ledgerPath, "--format", "xml"}, &stdout, &stderr); code != 2 {
		t.Fatalf("invalid format exit = %d, want 2", code)
	}

	// Missing ledger file -> exit 1.
	stdout.Reset()
	stderr.Reset()
	if code := app.run([]string{"report", "--ledger", filepath.Join(tmp, "nope.json")}, &stdout, &stderr); code != 1 {
		t.Fatalf("missing ledger exit = %d, want 1", code)
	}
}

func TestServeCommandSecurityAndWiring(t *testing.T) {
	stateDir := t.TempDir()
	store, err := state.NewFileStore(stateDir)
	if err != nil {
		t.Fatalf("new file store: %v", err)
	}
	if _, err := store.CreateTask(state.Task{ID: "srv-task", ProjectID: "proj-srv", Title: "Serve test"}, "op"); err != nil {
		t.Fatalf("create task: %v", err)
	}

	t.Run("rejects non-loopback addresses", func(t *testing.T) {
		badAddrs := []string{
			"0.0.0.0:8787",
			"[::]:8787",
			":8787",
			"192.168.1.10:8787",
			"example.com:8787",
		}
		for _, addr := range badAddrs {
			called := false
			app := newTestApp(
				map[string]string{"FRAGUA_API_TOKEN": testBearerToken},
				func(string, http.Handler) error {
					called = true
					return nil
				},
			)
			var stdout, stderr bytes.Buffer
			code := app.run([]string{"serve", "--state-dir", stateDir, "--addr", addr}, &stdout, &stderr)
			if code == 0 {
				t.Errorf("addr %q: expected non-zero exit code", addr)
			}
			if called {
				t.Errorf("addr %q: serveFn must not be called for non-loopback addr", addr)
			}
			if strings.Contains(stdout.String(), testBearerToken) || strings.Contains(stderr.String(), testBearerToken) {
				t.Errorf("addr %q: bearer token leaked in output", addr)
			}
		}
	})

	t.Run("rejects missing and weak tokens without leaking secret", func(t *testing.T) {
		cases := []struct {
			name  string
			token string
		}{
			{"empty token", ""},
			{"short weak token", "short-secret-123"},
			{"whitespace token", "token-with-space-0123456789abcdef "},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				called := false
				app := newTestApp(
					map[string]string{"FRAGUA_API_TOKEN": tc.token},
					func(string, http.Handler) error {
						called = true
						return nil
					},
				)
				var stdout, stderr bytes.Buffer
				code := app.run([]string{"serve", "--state-dir", stateDir}, &stdout, &stderr)
				if code == 0 {
					t.Fatalf("expected non-zero exit code for %s", tc.name)
				}
				if called {
					t.Fatal("serveFn must not be called with invalid token")
				}
				if tc.token != "" && (strings.Contains(stdout.String(), tc.token) || strings.Contains(stderr.String(), tc.token)) {
					t.Fatalf("token leaked in output! stdout=%q stderr=%q", stdout.String(), stderr.String())
				}
			})
		}
	})

	t.Run("wires hardened api.Server and serves requests via httptest without binding socket", func(t *testing.T) {
		var capturedAddr string
		var capturedHandler http.Handler

		app := newTestApp(
			map[string]string{"CUSTOM_TOKEN_ENV": testBearerToken},
			func(addr string, handler http.Handler) error {
				capturedAddr = addr
				capturedHandler = handler
				return nil
			},
		)

		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"serve",
			"--state-dir", stateDir,
			"--addr", "127.0.0.1:8787",
			"--token-env", "CUSTOM_TOKEN_ENV",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("serve exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if capturedAddr != "127.0.0.1:8787" || capturedHandler == nil {
			t.Fatalf("serveFn received addr=%q handler=%v", capturedAddr, capturedHandler)
		}
		if strings.Contains(stdout.String(), testBearerToken) || strings.Contains(stderr.String(), testBearerToken) {
			t.Fatalf("bearer token leaked in serve output! stdout=%q stderr=%q", stdout.String(), stderr.String())
		}

		// Unauthenticated request -> 401.
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/healthz", nil)
		req.Host = "127.0.0.1:8787"
		rec := httptest.NewRecorder()
		capturedHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated /healthz status = %d, want 401", rec.Code)
		}

		// Authenticated request -> 200 and lists task from FileStore.
		req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/api/v1/projects/proj-srv/tasks", nil)
		req.Host = "127.0.0.1:8787"
		req.Header.Set("Authorization", "Bearer "+testBearerToken)
		rec = httptest.NewRecorder()
		capturedHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("authenticated tasks status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}
		var list api.TaskListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatalf("decode api task list: %v", err)
		}
		if len(list.Tasks) != 1 || list.Tasks[0].ID != "srv-task" {
			t.Fatalf("unexpected api tasks: %+v", list.Tasks)
		}
	})

	t.Run("hardened HTTP server has explicit timeouts", func(t *testing.T) {
		srv, err := newHardenedHTTPServer("127.0.0.1:8787", http.NotFoundHandler())
		if err != nil {
			t.Fatalf("newHardenedHTTPServer: %v", err)
		}
		if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 {
			t.Fatalf("expected all explicit timeouts > 0, got %+v", srv)
		}
		if _, err := newHardenedHTTPServer("0.0.0.0:8787", http.NotFoundHandler()); err == nil {
			t.Fatal("expected non-loopback addr error from newHardenedHTTPServer")
		}
	})

	t.Run("propagates serveFn error as exit 1", func(t *testing.T) {
		app := newTestApp(
			map[string]string{"FRAGUA_API_TOKEN": testBearerToken},
			func(string, http.Handler) error {
				return errors.New("listener closed unexpectedly")
			},
		)
		var stdout, stderr bytes.Buffer
		code := app.run([]string{"serve", "--state-dir", stateDir}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("serve error exit = %d, want 1", code)
		}
	})
}

func TestEndToEndLocalLifecycle(t *testing.T) {
	stateDir := t.TempDir()
	ledgerPath := filepath.Join(t.TempDir(), "telemetry.json")
	realManifest := filepath.Join("..", "..", "infra", "lima", "factory.yaml")
	realFactoryctl := filepath.Join("..", "..", "infra", "lima", "factoryctl")

	baseTime := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
	now := baseTime
	clock := func() time.Time { return now }

	var servedHandler http.Handler
	app := newTestApp(
		map[string]string{"FRAGUA_API_TOKEN": testBearerToken},
		func(_ string, h http.Handler) error {
			servedHandler = h
			return nil
		},
	)
	app.now = clock

	execCLI := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := app.run(args, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("fragua %v failed: exit=%d stdout=%q stderr=%q", args, code, stdout.String(), stderr.String())
		}
		return stdout.String()
	}

	// 1. doctor
	docOut := execCLI("doctor", "--manifest", realManifest, "--factoryctl", realFactoryctl)
	if !strings.Contains(docOut, "PASS") {
		t.Fatalf("doctor output missing PASS: %q", docOut)
	}

	// 2. task create
	execCLI("task", "create", "--state-dir", stateDir, "--project", "fragua", "--id", "issue-26", "--title", "Wire local CLI", "--budget-usd", "25.0")

	// 3. plan record
	planJSON := execCLI("plan", "record", "--state-dir", stateDir, "--project", "fragua", "--task", "issue-26", "--summary", "Implement subcommands and tests", "--files", "cmd/fragua/main.go,cmd/fragua/commands.go", "--json")
	var planRec struct {
		PlanVersion int    `json:"plan_version"`
		PlanHash    string `json:"plan_hash"`
	}
	if err := json.Unmarshal([]byte(planJSON), &planRec); err != nil {
		t.Fatalf("decode plan record: %v", err)
	}

	// 4. approve plan
	execCLI("approve", "plan", "--state-dir", stateDir, "--project", "fragua", "--task", "issue-26", "--version", "1", "--hash", planRec.PlanHash, "--by", "operator-1", "--note", "Approved")

	// Simulate worker progression (planning -> awaiting -> running with SHAs) so approve publish & reconcile are meaningful.
	store, err := state.NewFileStore(stateDir, state.WithClock(clock))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, err := store.TransitionExecution("fragua", "issue-26", state.ExecutionPlanning, "plan", "worker"); err != nil {
		t.Fatalf("transition planning: %v", err)
	}
	if _, err := store.TransitionExecution("fragua", "issue-26", state.ExecutionAwaitingPlanApproval, "await", "worker"); err != nil {
		t.Fatalf("transition awaiting: %v", err)
	}
	if _, err := store.AcquireLease("fragua", "issue-26", "worker-1", 1*time.Minute); err != nil {
		t.Fatalf("acquire lease: %v", err)
	}
	if _, err := store.StartAttempt("fragua", "issue-26", state.StartAttemptInput{
		AttemptID: "att-1",
		Actor:     "worker-1",
		BaseSHA:   "baseaaa",
		DiffSHA:   "diffbbb",
		HeadSHA:   "headccc",
	}); err != nil {
		t.Fatalf("start attempt: %v", err)
	}

	// 5. approve publish
	execCLI("approve", "publish", "--state-dir", stateDir, "--project", "fragua", "--task", "issue-26", "--diff-sha", "diffbbb", "--head-sha", "headccc", "--by", "operator-1", "--note", "Ship it")

	// 6. reconcile after lease expiry
	now = baseTime.Add(5 * time.Minute)
	recJSON := execCLI("reconcile", "--state-dir", stateDir, "--project", "fragua", "--json")
	if !strings.Contains(recJSON, string(recovery.ActionSafeResume)) {
		t.Fatalf("expected safe_resume in reconcile output, got %q", recJSON)
	}

	// 7. stop
	stopJSON := execCLI("stop", "--state-dir", stateDir, "--project", "fragua", "--task", "issue-26", "--by", "operator-1", "--reason", "end of lifecycle test", "--json")
	var stopRep control.StopReport
	if err := json.Unmarshal([]byte(stopJSON), &stopRep); err != nil {
		t.Fatalf("decode stop report: %v", err)
	}
	if !stopRep.ConfirmedStopped || stopRep.ExternalReverted {
		t.Fatalf("unexpected stop report: %+v", stopRep)
	}

	// 8. report
	col := telemetry.NewCollector()
	if err := col.UpsertTask(telemetry.TaskRecord{
		TaskID:               "issue-26",
		Category:             telemetry.CategoryFeature,
		Attempts:             1,
		Accepted:             true,
		BaselineHumanMinutes: 60,
		BaselineSource:       telemetry.BaselineMeasured,
		Costs: telemetry.CostBreakdown{
			VariableModelUSD:   model.CostUSD(0.50),
			HumanActiveMinutes: 20,
			HumanReviewMinutes: 10,
		},
	}); err != nil {
		t.Fatalf("upsert telemetry: %v", err)
	}
	if err := col.SaveJSON(ledgerPath); err != nil {
		t.Fatalf("save ledger: %v", err)
	}
	repOut := execCLI("report", "--ledger", ledgerPath, "--format", "markdown")
	if !strings.Contains(repOut, "# Fragua Economy & Telemetry Report") {
		t.Fatalf("unexpected markdown report: %q", repOut)
	}

	// 9. serve via injectable serveFn + httptest.ResponseRecorder
	execCLI("serve", "--state-dir", stateDir, "--addr", "127.0.0.1:8787", "--ledger", ledgerPath)
	if servedHandler == nil {
		t.Fatal("expected servedHandler to be captured")
	}

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/api/v1/projects/fragua/tasks/issue-26", nil)
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Authorization", "Bearer "+testBearerToken)
	rec := httptest.NewRecorder()
	servedHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET task via serve handler: status=%d body=%q", rec.Code, rec.Body.String())
	}
	var detail api.TaskDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode task detail: %v", err)
	}
	if detail.ExecutionStatus != state.ExecutionStopped || !detail.HasValidPlanApproval || !detail.HasValidPublishApproval || detail.Telemetry == nil {
		t.Fatalf("unexpected task detail from served API: %+v", detail)
	}
}

type failingStopSandbox struct {
	stopErr error
}

func (f failingStopSandbox) PrepareTask(context.Context, sandbox.TaskPrepareRequest) (sandbox.PreparedTask, error) {
	return sandbox.PreparedTask{}, nil
}

func (f failingStopSandbox) Exec(context.Context, sandbox.ExecRequest) (sandbox.ExecResult, error) {
	return sandbox.ExecResult{}, nil
}

func (f failingStopSandbox) Cleanup(context.Context, string) error {
	return nil
}

func (f failingStopSandbox) Stop(context.Context) error {
	return f.stopErr
}

func TestSubcommandHelpAndEdgeCases(t *testing.T) {
	stateDir := t.TempDir()
	realManifest := filepath.Join("..", "..", "infra", "lima", "factory.yaml")
	realFactoryctl := filepath.Join("..", "..", "infra", "lima", "factoryctl")
	app := newTestApp(map[string]string{"FRAGUA_API_TOKEN": testBearerToken}, func(string, http.Handler) error {
		return http.ErrServerClosed
	})

	t.Run("help and usage paths across subcommands", func(t *testing.T) {
		okCases := [][]string{
			{"task", "help"},
			{"plan", "help"},
			{"approve", "help"},
			{"doctor", "--help"},
			{"report", "--help"},
		}
		for _, args := range okCases {
			var stdout, stderr bytes.Buffer
			if code := app.run(args, &stdout, &stderr); code != 0 {
				t.Errorf("args %v: exit = %d, want 0 (stderr=%q)", args, code, stderr.String())
			}
		}

		usageErrCases := [][]string{
			{"doctor", "extra-positional"},
			{"plan"},
			{"plan", "unknown"},
			{"plan", "record", "--state-dir", stateDir},
			{"approve"},
			{"approve", "unknown"},
			{"approve", "plan", "--state-dir", stateDir, "--project", "p", "--task", "t", "--version", "0", "--hash", "abc", "--by", "alice"},
			{"approve", "publish", "--state-dir", stateDir, "--project", "p", "--task", "t"},
			{"reconcile", "--state-dir", stateDir},
			{"reconcile", "--state-dir", stateDir, "--project", "p", "--stale-threshold", "0s"},
			{"stop", "--state-dir", stateDir, "--project", "p"},
			{"report"},
			{"serve"},
			{"serve", "--state-dir", stateDir, "--token-env", "BAD=ENV"},
		}
		for _, args := range usageErrCases {
			var stdout, stderr bytes.Buffer
			if code := app.run(args, &stdout, &stderr); code != 2 {
				t.Errorf("args %v: exit = %d, want 2 (stdout=%q stderr=%q)", args, code, stdout.String(), stderr.String())
			}
		}
	})

	t.Run("doctor json pass and fail", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := app.run([]string{"doctor", "--manifest", realManifest, "--factoryctl", realFactoryctl, "--json"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("doctor json pass exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		var out struct {
			OK     bool          `json:"ok"`
			Checks []doctorCheck `json:"checks"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("decode doctor json: %v", err)
		}
		if !out.OK || len(out.Checks) != 2 {
			t.Fatalf("unexpected doctor json: %+v", out)
		}

		stdout.Reset()
		stderr.Reset()
		code = app.run([]string{"doctor", "--manifest", filepath.Join(stateDir, "missing.yaml"), "--factoryctl", realFactoryctl, "--json"}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("doctor json fail exit = %d, want 1", code)
		}
	})

	t.Run("empty task list, duplicate create, rich task show, text outputs", func(t *testing.T) {
		emptyDir := t.TempDir()
		// Add a stray file and invalid project dir under projects/ to verify listProjectIDs skips them safely.
		if err := os.MkdirAll(filepath.Join(emptyDir, "projects", ".hidden"), 0o700); err != nil {
			t.Fatalf("mkdir hidden: %v", err)
		}
		if err := os.WriteFile(filepath.Join(emptyDir, "projects", "not-a-dir.txt"), []byte("x"), 0o600); err != nil {
			t.Fatalf("write stray file: %v", err)
		}

		var stdout, stderr bytes.Buffer
		if code := app.run([]string{"task", "list", "--state-dir", emptyDir}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "no tasks found") {
			t.Fatalf("empty task list: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}

		// Invalid project ID returns exit 1.
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{"task", "list", "--state-dir", emptyDir, "--project", "../escape"}, &stdout, &stderr); code != 1 {
			t.Fatalf("invalid project filter exit = %d, want 1", code)
		}

		// Create task, then duplicate create fails with exit 1.
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{"task", "create", "--state-dir", stateDir, "--project", "p1", "--id", "t1", "--title", "First"}, &stdout, &stderr); code != 0 {
			t.Fatalf("create failed: %s", stderr.String())
		}
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{"task", "create", "--state-dir", stateDir, "--project", "p1", "--id", "t1", "--title", "Dup"}, &stdout, &stderr); code != 1 {
			t.Fatalf("duplicate create exit = %d, want 1", code)
		}

		// Text plan record without --files.
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{"plan", "record", "--state-dir", stateDir, "--project", "p1", "--task", "t1", "--summary", "Text plan"}, &stdout, &stderr); code != 0 {
			t.Fatalf("plan record text failed: %s", stderr.String())
		}
		if !strings.Contains(stdout.String(), "plan_version=1") || !strings.Contains(stdout.String(), "plan_hash=") {
			t.Fatalf("unexpected plan record text: %q", stdout.String())
		}

		// Nonexistent task plan record -> exit 1.
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{"plan", "record", "--state-dir", stateDir, "--project", "p1", "--task", "missing", "--summary", "Nope"}, &stdout, &stderr); code != 1 {
			t.Fatalf("missing task plan record exit = %d, want 1", code)
		}

		// Approve plan JSON.
		store, err := state.NewFileStore(stateDir, state.WithClock(app.now))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		task, err := store.GetTask("p1", "t1")
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		plan, _ := task.CurrentPlan()

		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{
			"approve", "plan",
			"--state-dir", stateDir,
			"--project", "p1",
			"--task", "t1",
			"--version", "1",
			"--hash", plan.ContentHash,
			"--by", "alice",
			"--json",
		}, &stdout, &stderr); code != 0 {
			t.Fatalf("approve plan json failed: %s", stderr.String())
		}

		// Transition and add attempt + SHAs + uncertain op to exercise rich task show text output.
		if _, err := store.TransitionExecution("p1", "t1", state.ExecutionPlanning, "plan", "w"); err != nil {
			t.Fatalf("planning: %v", err)
		}
		if _, err := store.TransitionExecution("p1", "t1", state.ExecutionAwaitingPlanApproval, "await", "w"); err != nil {
			t.Fatalf("await: %v", err)
		}
		if _, err := store.StartAttempt("p1", "t1", state.StartAttemptInput{
			AttemptID: "att-show",
			Actor:     "w",
			BaseSHA:   "b1",
			DiffSHA:   "d1",
			HeadSHA:   "h1",
		}); err != nil {
			t.Fatalf("start attempt: %v", err)
		}
		if _, err := store.RecordUncertainOp("p1", "t1", "att-show", state.UncertainOperation{
			ID:      "op-1",
			Kind:    "pr_create",
			Intent:  "open draft pr",
			Outcome: state.OutcomeUnknown,
		}, "w"); err != nil {
			t.Fatalf("record uncertain op: %v", err)
		}

		// Text approve publish.
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{
			"approve", "publish",
			"--state-dir", stateDir,
			"--project", "p1",
			"--task", "t1",
			"--diff-sha", "d1",
			"--head-sha", "h1",
			"--by", "alice",
		}, &stdout, &stderr); code != 0 {
			t.Fatalf("approve publish text failed: %s", stderr.String())
		}

		// Rich task show text output (with SHAs, no lease, plan, approvals, uncertain ops).
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{"task", "show", "--state-dir", stateDir, "--project", "p1", "--id", "t1"}, &stdout, &stderr); code != 0 {
			t.Fatalf("rich task show failed: %s", stderr.String())
		}
		showText := stdout.String()
		for _, want := range []string{"SHAs:", "Lease: none", "Latest Plan: v1", "Approvals: 2 total", "Uncertain Operations: 1", "op-1"} {
			if !strings.Contains(showText, want) {
				t.Errorf("rich task show missing %q:\n%s", want, showText)
			}
		}

		// Reconcile text output (empty project and populated project).
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{"reconcile", "--state-dir", stateDir, "--project", "empty-proj"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "no tasks found") {
			t.Fatalf("empty reconcile text: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{"reconcile", "--state-dir", stateDir, "--project", "p1"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "action=escalate_human") {
			t.Fatalf("reconcile text: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{"reconcile", "--state-dir", stateDir, "--project", "../bad"}, &stdout, &stderr); code != 1 {
			t.Fatalf("invalid project reconcile exit = %d, want 1", code)
		}
	})

	t.Run("stop explicit failure path and error paths", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		// Nonexistent task -> exit 1.
		if code := app.run([]string{"stop", "--state-dir", stateDir, "--project", "p1", "--task", "missing", "--by", "alice", "--reason", "halt"}, &stdout, &stderr); code != 1 {
			t.Fatalf("stop missing task exit = %d, want 1", code)
		}

		// Sandbox stop failure -> latch persisted, explicit failure reported, exit 1.
		failApp := newTestApp(nil, nil)
		failApp.sandboxRunner = failingStopSandbox{stopErr: errors.New("vm stop timeout")}
		stdout.Reset()
		stderr.Reset()
		if code := failApp.run([]string{"stop", "--state-dir", stateDir, "--project", "p1", "--task", "t1", "--by", "alice", "--reason", "halt"}, &stdout, &stderr); code != 1 {
			t.Fatalf("stop sandbox failure exit = %d, want 1", code)
		}
		if !strings.Contains(stdout.String(), "explicit_failure:") || !strings.Contains(stdout.String(), "external_reverted=false") {
			t.Errorf("expected explicit_failure and external_reverted=false in stdout, got %q", stdout.String())
		}
	})

	t.Run("serve ErrServerClosed returns 0, invalid ledger returns 1, defaultServe rejects non-loopback", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := app.run([]string{"serve", "--state-dir", stateDir}, &stdout, &stderr); code != 0 {
			t.Fatalf("serve ErrServerClosed exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{"serve", "--state-dir", stateDir, "--ledger", filepath.Join(stateDir, "missing.json")}, &stdout, &stderr); code != 1 {
			t.Fatalf("serve missing ledger exit = %d, want 1", code)
		}
		if err := defaultServe("0.0.0.0:8787", http.NotFoundHandler()); err == nil {
			t.Fatal("defaultServe must fail closed on non-loopback address")
		}
	})
}

func TestServeCommandWiresGUIEndpoints(t *testing.T) {
	stateDir := t.TempDir()
	realManifest := filepath.Join("..", "..", "infra", "lima", "factory.yaml")
	realFactoryctl := filepath.Join("..", "..", "infra", "lima", "factoryctl")

	var capturedHandler http.Handler
	app := newTestApp(
		map[string]string{"FRAGUA_API_TOKEN": testBearerToken},
		func(_ string, h http.Handler) error {
			capturedHandler = h
			return nil
		},
	)
	app.processInspector = &fakeProcessInspector{alive: map[int]bool{}}

	var stdout, stderr bytes.Buffer
	code := app.run([]string{
		"serve",
		"--state-dir", stateDir,
		"--addr", "127.0.0.1:8787",
		"--manifest", realManifest,
		"--factoryctl", realFactoryctl,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("serve exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if capturedHandler == nil {
		t.Fatal("expected capturedHandler to be non-nil")
	}

	doReq := func(method, path string, body string) *httptest.ResponseRecorder {
		t.Helper()
		var rdr *strings.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		} else {
			rdr = strings.NewReader("")
		}
		req := httptest.NewRequest(method, "http://127.0.0.1:8787"+path, rdr)
		req.Host = "127.0.0.1:8787"
		req.Header.Set("Authorization", "Bearer "+testBearerToken)
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(api.ActorHeader, "cli-operator")
		}
		rec := httptest.NewRecorder()
		capturedHandler.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /api/v1/doctor
	rec := doReq(http.MethodGet, "/api/v1/doctor", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/doctor = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var doc api.DoctorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || !doc.OK {
		t.Fatalf("unexpected doctor response: %+v (err=%v)", doc, err)
	}

	// 2. POST /api/v1/projects/gui-cli/tasks
	rec = doReq(http.MethodPost, "/api/v1/projects/gui-cli/tasks", `{"id":"t-1","title":"Serve parity task","budget_usd":10}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST task = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}

	// 3. GET /api/v1/projects
	rec = doReq(http.MethodGet, "/api/v1/projects", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET projects = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var projResp api.ProjectListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &projResp); err != nil || len(projResp.Projects) != 1 || projResp.Projects[0] != "gui-cli" {
		t.Fatalf("unexpected projects response: %+v (err=%v)", projResp, err)
	}

	// 4. POST /api/v1/projects/gui-cli/tasks/t-1/plans
	rec = doReq(http.MethodPost, "/api/v1/projects/gui-cli/tasks/t-1/plans", `{"summary":"CLI serve plan","files":["cmd/fragua/commands.go"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST plan = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var planResp api.RecordPlanResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &planResp); err != nil || planResp.PlanVersion != 1 || len(planResp.PlanHash) != 64 {
		t.Fatalf("unexpected plan response: %+v (err=%v)", planResp, err)
	}

	// 5. POST /api/v1/projects/gui-cli/reconcile
	rec = doReq(http.MethodPost, "/api/v1/projects/gui-cli/reconcile", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST reconcile = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var recResp api.ReconcileResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &recResp); err != nil || len(recResp.Outcomes) != 1 || recResp.HostAvailabilityNote == "" {
		t.Fatalf("unexpected reconcile response: %+v (err=%v)", recResp, err)
	}

	// 6. POST /api/v1/projects/gui-cli/tasks/t-1/stop
	rec = doReq(http.MethodPost, "/api/v1/projects/gui-cli/tasks/t-1/stop", `{"actor":"cli-operator","reason":"verify stop wiring"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST stop = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var stopRep control.StopReport
	if err := json.Unmarshal(rec.Body.Bytes(), &stopRep); err != nil || !stopRep.ConfirmedStopped || !stopRep.StopLatchPersisted || stopRep.ExternalReverted {
		t.Fatalf("unexpected stop report: %+v (err=%v)", stopRep, err)
	}

	// 7. GET /api/v1/telemetry/report (without --ledger -> valid zero-spend partial-data report)
	rec = doReq(http.MethodGet, "/api/v1/telemetry/report", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET telemetry report = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var rep telemetry.EconomyReport
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil || !rep.PartialData || rep.TotalDirectCostUSD != 0 {
		t.Fatalf("unexpected zero-spend report: %+v (err=%v)", rep, err)
	}
}

func TestServeWiresWorkbenchParityEndpoints(t *testing.T) {
	stateDir := t.TempDir()
	tasksDir := filepath.Join("..", "..", "benchmark", "tasks")
	repoDir := filepath.Join("..", "..", "benchmark", "repo-a")

	var servedHandler http.Handler
	app := newTestApp(
		map[string]string{
			"FRAGUA_API_TOKEN": testBearerToken,
		},
		func(_ string, h http.Handler) error {
			servedHandler = h
			return nil
		},
	)
	app.benchmarkVerifier = &fakeCLIBenchmarkVerifier{}

	var stdout, stderr bytes.Buffer
	code := app.run([]string{
		"serve",
		"--state-dir", stateDir,
		"--addr", "127.0.0.1:8787",
		"--tasks-dir", tasksDir,
		"--repo-dir", repoDir,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("serve exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if servedHandler == nil {
		t.Fatal("expected servedHandler to be captured")
	}

	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		var rdr *strings.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		} else {
			rdr = strings.NewReader("")
		}
		req := httptest.NewRequest(method, "http://127.0.0.1:8787"+path, rdr)
		req.Host = "127.0.0.1:8787"
		req.Header.Set("Authorization", "Bearer "+testBearerToken)
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(api.ActorHeader, "cli-operator")
		}
		rec := httptest.NewRecorder()
		servedHandler.ServeHTTP(rec, req)
		return rec
	}

	// 1. POST /api/v1/model/smoke updates the default in-memory telemetry collector (even without --ledger).
	rec := doReq(http.MethodPost, "/api/v1/model/smoke", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/model/smoke = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	rec = doReq(http.MethodGet, "/api/v1/telemetry/report", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET telemetry after smoke = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var smokeRep telemetry.EconomyReport
	if err := json.Unmarshal(rec.Body.Bytes(), &smokeRep); err != nil {
		t.Fatalf("decode smoke telemetry report: %v", err)
	}
	if smokeRep.TotalModelCalls != 1 || smokeRep.TotalInputTokens != 42 || smokeRep.TotalOutputTokens != 18 {
		t.Fatalf("expected smoke run reflected in serve telemetry report, got %+v", smokeRep)
	}

	// 2. POST /api/v1/benchmark/run uses --tasks-dir and --repo-dir defaults and updates telemetry report.
	rec = doReq(http.MethodPost, "/api/v1/benchmark/run", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/benchmark/run = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var benchResp api.BenchmarkRunResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &benchResp); err != nil {
		t.Fatalf("decode benchmark response: %v", err)
	}
	if !benchResp.Result.CompletedAllTasks || len(benchResp.Result.Tasks) != 10 {
		t.Fatalf("unexpected benchmark response: completed=%v len=%d", benchResp.Result.CompletedAllTasks, len(benchResp.Result.Tasks))
	}

	rec = doReq(http.MethodGet, "/api/v1/telemetry/report", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET telemetry after benchmark = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var benchRep telemetry.EconomyReport
	if err := json.Unmarshal(rec.Body.Bytes(), &benchRep); err != nil {
		t.Fatalf("decode benchmark telemetry report: %v", err)
	}
	if benchRep.TotalTasks != 10 || benchRep.AcceptedWithinCorrectionLimit != 8 || benchRep.SpecialCasesEscalatedCorrectly != 2 {
		t.Fatalf("expected benchmark reflected in serve telemetry report, got %+v", benchRep)
	}
}
