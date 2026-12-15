package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
)

type stubGitPusher struct {
	calls  []PushRequest
	onPush func(ctx context.Context, req PushRequest) error
}

func (s *stubGitPusher) PushBranch(ctx context.Context, req PushRequest) error {
	s.calls = append(s.calls, req)
	if s.onPush != nil {
		return s.onPush(ctx, req)
	}
	return nil
}

type stubGitHubClient struct {
	prCalls    []CreatePRRequest
	checkCalls []string
	onCreatePR func(ctx context.Context, req CreatePRRequest) (PullRequestRef, error)
	onChecks   func(ctx context.Context, owner, repo, sha string) (CommitChecks, error)
}

func (s *stubGitHubClient) CreatePullRequest(ctx context.Context, req CreatePRRequest) (PullRequestRef, error) {
	s.prCalls = append(s.prCalls, req)
	if s.onCreatePR != nil {
		return s.onCreatePR(ctx, req)
	}
	return PullRequestRef{
		Number:     1,
		URL:        "https://github.com/" + req.Owner + "/" + req.Repo + "/pull/1",
		State:      "open",
		HeadBranch: req.Head,
		BaseBranch: req.Base,
	}, nil
}

func (s *stubGitHubClient) GetCommitChecks(ctx context.Context, owner, repo, sha string) (CommitChecks, error) {
	s.checkCalls = append(s.checkCalls, owner+"/"+repo+"@"+sha)
	if s.onChecks != nil {
		return s.onChecks(ctx, owner, repo, sha)
	}
	return CommitChecks{Owner: owner, Repo: repo, HeadSHA: sha}, nil
}

type taskFixture struct {
	store      *state.FileStore
	rootDir    string
	projectID  state.ProjectID
	taskID     state.TaskID
	attemptID  state.AttemptID
	baseSHA    string
	diffSHA    string
	headSHA    string
	diffPkg    DiffPackage
	approvalID state.ApprovalID
}

func setupApprovedTaskFixture(t *testing.T, withPublishApproval bool) taskFixture {
	t.Helper()

	rootDir := t.TempDir()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	store, err := state.NewFileStore(rootDir, state.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewFileStore(): %v", err)
	}

	baseDir := t.TempDir()
	headDir := t.TempDir()
	writeTestFile(t, baseDir, "src/app.go", "package src\n\nfunc Value() int { return 1 }\n")
	writeTestFile(t, headDir, "src/app.go", "package src\n\nfunc Value() int { return 2 }\n")

	diffPkg, err := PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
	if err != nil {
		t.Fatalf("PackageWorkspaceDiff(): %v", err)
	}

	projectID := state.ProjectID("proj-pilot")
	taskID := state.TaskID("task-001")
	attemptID := state.AttemptID("att-001")
	baseSHA := "1111111111111111111111111111111111111111"
	headSHA := "2222222222222222222222222222222222222222"

	if _, err := store.CreateTask(state.Task{
		ID:        taskID,
		ProjectID: projectID,
		Title:     "Fix Value() return",
	}, "operator"); err != nil {
		t.Fatalf("CreateTask(): %v", err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionPlanning, "plan", "orchestrator"); err != nil {
		t.Fatalf("TransitionExecution(planning): %v", err)
	}
	plan, err := store.RecordPlan(projectID, taskID, state.PlanRevision{
		Summary:     "Update Value() to return 2",
		ContentHash: state.ComputeSHA256([]byte("plan-v1")),
	}, "orchestrator")
	if err != nil {
		t.Fatalf("RecordPlan(): %v", err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionAwaitingPlanApproval, "await", "orchestrator"); err != nil {
		t.Fatalf("TransitionExecution(awaiting_plan_approval): %v", err)
	}
	if _, err := store.RecordApproval(projectID, taskID, state.Approval{
		ID:          state.ApprovalID("app-plan-1"),
		Scope:       state.ApprovalScopePlan,
		Approver:    "human-reviewer",
		ActorType:   state.ActorHuman,
		PlanVersion: plan.Version,
		PlanHash:    plan.ContentHash,
		Decision:    state.DecisionApproved,
	}); err != nil {
		t.Fatalf("RecordApproval(plan): %v", err)
	}
	if _, err := store.StartAttempt(projectID, taskID, state.StartAttemptInput{
		AttemptID: attemptID,
		Actor:     "worker",
		BaseSHA:   baseSHA,
	}); err != nil {
		t.Fatalf("StartAttempt(): %v", err)
	}
	if _, err := store.UpdateTaskSHAs(projectID, taskID, baseSHA, diffPkg.DiffSHA, headSHA, "worker"); err != nil {
		t.Fatalf("UpdateTaskSHAs(): %v", err)
	}

	approvalID := state.ApprovalID("app-pub-1")
	if withPublishApproval {
		if _, err := store.RecordApproval(projectID, taskID, state.Approval{
			ID:        approvalID,
			Scope:     state.ApprovalScopePublish,
			Approver:  "human-reviewer",
			ActorType: state.ActorHuman,
			TargetSHA: headSHA,
			Decision:  state.DecisionApproved,
			Reason:    "Reviewed diff out-of-prompt",
		}); err != nil {
			t.Fatalf("RecordApproval(publish): %v", err)
		}
	}

	return taskFixture{
		store:      store,
		rootDir:    rootDir,
		projectID:  projectID,
		taskID:     taskID,
		attemptID:  attemptID,
		baseSHA:    baseSHA,
		diffSHA:    diffPkg.DiffSHA,
		headSHA:    headSHA,
		diffPkg:    diffPkg,
		approvalID: approvalID,
	}
}

func TestPublishAuthorizedPRHappyPathEndToEnd(t *testing.T) {
	fx := setupApprovedTaskFixture(t, true)

	// Offline GitHub HTTP server over net.Pipe.
	srv := newOfflineGitHubServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/g-latam/fragua/pulls" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{
			"number": 77,
			"html_url": "https://github.com/g-latam/fragua/pull/77",
			"state": "open",
			"draft": false,
			"head": {"ref": "feat/sh0-10-fix", "sha": "` + fx.headSHA + `"},
			"base": {"ref": "main"}
		}`))
	}))

	ghClient, err := NewHTTPGitHubClient(GitHubConfig{
		BaseURL:    srv.URL,
		Token:      "offline-token",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPGitHubClient(): %v", err)
	}

	sawUncertainOpBeforePush := false
	pusher := &stubGitPusher{
		onPush: func(ctx context.Context, req PushRequest) error {
			// Verify uncertain op intent was durably recorded BEFORE push executed.
			task, err := fx.store.GetTask(fx.projectID, fx.taskID)
			if err != nil {
				return err
			}
			if len(task.Attempts) == 1 && task.Attempts[0].HasUnresolvedUncertainOps() {
				sawUncertainOpBeforePush = true
			}
			return nil
		},
	}

	pub, err := NewPublisher(fx.store, pusher, ghClient)
	if err != nil {
		t.Fatalf("NewPublisher(): %v", err)
	}

	res, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
		ProjectID:   fx.projectID,
		TaskID:      fx.taskID,
		AttemptID:   fx.attemptID,
		TargetRepo:  "g-latam/fragua",
		HeadBranch:  "feat/sh0-10-fix",
		BaseBranch:  "main",
		Title:       "fix: return 2 from Value()",
		Body:        "Redacted PR summary.",
		DiffSHA:     fx.diffSHA,
		HeadSHA:     fx.headSHA,
		DiffPayload: fx.diffPkg.Patch,
	})
	if err != nil {
		t.Fatalf("PublishAuthorizedPR() error: %v", err)
	}

	if !sawUncertainOpBeforePush {
		t.Errorf("expected uncertain op to be recorded BEFORE GitPusher.PushBranch was invoked")
	}
	if len(pusher.calls) != 1 {
		t.Fatalf("pusher calls = %d, want 1", len(pusher.calls))
	}
	if pusher.calls[0].Owner != "g-latam" || pusher.calls[0].Repo != "fragua" ||
		pusher.calls[0].Branch != "feat/sh0-10-fix" || pusher.calls[0].HeadSHA != fx.headSHA {
		t.Errorf("unexpected PushRequest: %+v", pusher.calls[0])
	}

	if res.PR.Number != 77 || res.PR.URL != "https://github.com/g-latam/fragua/pull/77" {
		t.Errorf("unexpected PublishResult.PR: %+v", res.PR)
	}
	if res.CIStatus != state.CIPending {
		t.Errorf("PublishResult.CIStatus = %q, want %q", res.CIStatus, state.CIPending)
	}
	if res.ApprovalID != fx.approvalID {
		t.Errorf("PublishResult.ApprovalID = %q, want %q", res.ApprovalID, fx.approvalID)
	}
	if !res.Artifact.Redacted || res.Artifact.Kind != "pull_request" {
		t.Errorf("unexpected PublishResult.Artifact: %+v", res.Artifact)
	}

	// Verify durable state invariants after publish.
	task, err := fx.store.GetTask(fx.projectID, fx.taskID)
	if err != nil {
		t.Fatalf("GetTask(): %v", err)
	}
	if task.CIStatus != state.CIPending {
		t.Errorf("persisted task.CIStatus = %q, want %q", task.CIStatus, state.CIPending)
	}
	// Core invariant: publishing NEVER implies acceptance.
	if task.AcceptanceStatus != state.AcceptancePending {
		t.Errorf("persisted task.AcceptanceStatus = %q, want %q (publishing must never accept)",
			task.AcceptanceStatus, state.AcceptancePending)
	}
	if task.ExecutionStatus != state.ExecutionRunning {
		t.Errorf("persisted task.ExecutionStatus = %q, want unchanged %q",
			task.ExecutionStatus, state.ExecutionRunning)
	}
	if len(task.Attempts) != 1 || task.Attempts[0].HasUnresolvedUncertainOps() {
		t.Errorf("expected uncertain op to be resolved after successful PR creation")
	}
	if len(task.Attempts[0].UncertainOps) != 1 || task.Attempts[0].UncertainOps[0].Outcome != state.OutcomeConfirmedApplied {
		t.Errorf("unexpected uncertain ops: %+v", task.Attempts[0].UncertainOps)
	}
	if len(task.Artifacts) != 1 || !task.Artifacts[0].Redacted || task.Artifacts[0].Kind != "pull_request" {
		t.Errorf("unexpected persisted artifacts: %+v", task.Artifacts)
	}
}

func TestPublishAuthorizedPRRejectsProtectedBranchAndInvalidRepo(t *testing.T) {
	fx := setupApprovedTaskFixture(t, true)
	pusher := &stubGitPusher{}
	gh := &stubGitHubClient{}
	pub, err := NewPublisher(fx.store, pusher, gh)
	if err != nil {
		t.Fatalf("NewPublisher(): %v", err)
	}

	for _, branch := range []string{"main", "master", "refs/heads/main", "refs/heads/master", "MAIN"} {
		_, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
			ProjectID:   fx.projectID,
			TaskID:      fx.taskID,
			TargetRepo:  "g-latam/fragua",
			HeadBranch:  branch,
			BaseBranch:  "release",
			Title:       "bad",
			DiffSHA:     fx.diffSHA,
			HeadSHA:     fx.headSHA,
			DiffPayload: fx.diffPkg.Patch,
		})
		if !errors.Is(err, ErrProtectedBranchForbidden) {
			t.Errorf("HeadBranch=%q error = %v, want ErrProtectedBranchForbidden", branch, err)
		}
	}

	for _, badRepo := range []string{"", "fragua", "a/b/c", "../evil/repo", "g-latam/fragua?x=1"} {
		_, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
			ProjectID:   fx.projectID,
			TaskID:      fx.taskID,
			TargetRepo:  badRepo,
			HeadBranch:  "feat/ok",
			BaseBranch:  "main",
			Title:       "bad repo",
			DiffSHA:     fx.diffSHA,
			HeadSHA:     fx.headSHA,
			DiffPayload: fx.diffPkg.Patch,
		})
		if !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("TargetRepo=%q error = %v, want ErrInvalidRequest", badRepo, err)
		}
	}

	if len(pusher.calls) != 0 || len(gh.prCalls) != 0 {
		t.Errorf("side effects occurred on invalid inputs: pusher=%d github=%d", len(pusher.calls), len(gh.prCalls))
	}
}

func TestPublishAuthorizedPRApprovalGateFailClosed(t *testing.T) {
	t.Run("missing publish approval fails closed", func(t *testing.T) {
		fx := setupApprovedTaskFixture(t, false)
		pusher := &stubGitPusher{}
		gh := &stubGitHubClient{}
		pub, _ := NewPublisher(fx.store, pusher, gh)

		_, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
			ProjectID:   fx.projectID,
			TaskID:      fx.taskID,
			TargetRepo:  "g-latam/fragua",
			HeadBranch:  "feat/fix",
			BaseBranch:  "main",
			Title:       "unapproved",
			DiffSHA:     fx.diffSHA,
			HeadSHA:     fx.headSHA,
			DiffPayload: fx.diffPkg.Patch,
		})
		if !errors.Is(err, ErrPublishNotApproved) {
			t.Fatalf("error = %v, want ErrPublishNotApproved", err)
		}
		if len(pusher.calls) != 0 || len(gh.prCalls) != 0 {
			t.Errorf("side effects occurred without publish approval")
		}
	})

	t.Run("rejected publish approval fails closed", func(t *testing.T) {
		fx := setupApprovedTaskFixture(t, false)
		if _, err := fx.store.RecordApproval(fx.projectID, fx.taskID, state.Approval{
			ID:        state.ApprovalID("app-pub-rej"),
			Scope:     state.ApprovalScopePublish,
			Approver:  "human-reviewer",
			ActorType: state.ActorHuman,
			TargetSHA: fx.headSHA,
			Decision:  state.DecisionRejected,
			Reason:    "Needs more tests",
		}); err != nil {
			t.Fatalf("RecordApproval(rejected): %v", err)
		}

		pusher := &stubGitPusher{}
		gh := &stubGitHubClient{}
		pub, _ := NewPublisher(fx.store, pusher, gh)

		_, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
			ProjectID:   fx.projectID,
			TaskID:      fx.taskID,
			TargetRepo:  "g-latam/fragua",
			HeadBranch:  "feat/fix",
			BaseBranch:  "main",
			Title:       "rejected",
			DiffSHA:     fx.diffSHA,
			HeadSHA:     fx.headSHA,
			DiffPayload: fx.diffPkg.Patch,
		})
		if !errors.Is(err, ErrPublishNotApproved) {
			t.Fatalf("error = %v, want ErrPublishNotApproved", err)
		}
		if len(pusher.calls) != 0 || len(gh.prCalls) != 0 {
			t.Errorf("side effects occurred after rejection")
		}
	})

	t.Run("tampered non-human approval in durable snapshot fails closed", func(t *testing.T) {
		fx := setupApprovedTaskFixture(t, true)
		taskPath := filepath.Join(fx.rootDir, "projects", string(fx.projectID), "tasks", string(fx.taskID)+".json")
		raw, err := os.ReadFile(taskPath)
		if err != nil {
			t.Fatalf("read task snapshot: %v", err)
		}
		var task state.Task
		if err := json.Unmarshal(raw, &task); err != nil {
			t.Fatalf("unmarshal task: %v", err)
		}
		for i := range task.Approvals {
			if task.Approvals[i].Scope == state.ApprovalScopePublish {
				task.Approvals[i].ActorType = state.ActorAgent
			}
		}
		tampered, _ := json.MarshalIndent(task, "", "  ")
		if err := os.WriteFile(taskPath, tampered, 0o600); err != nil {
			t.Fatalf("write tampered task: %v", err)
		}

		pusher := &stubGitPusher{}
		gh := &stubGitHubClient{}
		pub, _ := NewPublisher(fx.store, pusher, gh)

		_, err = pub.PublishAuthorizedPR(context.Background(), PublishRequest{
			ProjectID:   fx.projectID,
			TaskID:      fx.taskID,
			TargetRepo:  "g-latam/fragua",
			HeadBranch:  "feat/fix",
			BaseBranch:  "main",
			Title:       "non-human",
			DiffSHA:     fx.diffSHA,
			HeadSHA:     fx.headSHA,
			DiffPayload: fx.diffPkg.Patch,
		})
		if !errors.Is(err, ErrPublishNotApproved) {
			t.Fatalf("error = %v, want ErrPublishNotApproved", err)
		}
		if len(pusher.calls) != 0 || len(gh.prCalls) != 0 {
			t.Errorf("side effects occurred with non-human approval")
		}
	})

	t.Run("stale approval after DiffSHA changes fails closed", func(t *testing.T) {
		fx := setupApprovedTaskFixture(t, true)
		newDiffSHA := state.ComputeSHA256([]byte("mutated-diff"))
		if _, err := fx.store.UpdateTaskSHAs(fx.projectID, fx.taskID, "", newDiffSHA, "", "worker"); err != nil {
			t.Fatalf("UpdateTaskSHAs(): %v", err)
		}

		pusher := &stubGitPusher{}
		gh := &stubGitHubClient{}
		pub, _ := NewPublisher(fx.store, pusher, gh)

		_, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
			ProjectID:   fx.projectID,
			TaskID:      fx.taskID,
			TargetRepo:  "g-latam/fragua",
			HeadBranch:  "feat/fix",
			BaseBranch:  "main",
			Title:       "stale diff",
			DiffSHA:     newDiffSHA,
			HeadSHA:     fx.headSHA,
			DiffPayload: fx.diffPkg.Patch,
		})
		if !errors.Is(err, ErrPublishNotApproved) {
			t.Fatalf("error = %v, want ErrPublishNotApproved", err)
		}
		if len(pusher.calls) != 0 || len(gh.prCalls) != 0 {
			t.Errorf("side effects occurred with stale diff approval")
		}
	})

	t.Run("request DiffSHA or HeadSHA mismatch against approved task fails closed", func(t *testing.T) {
		fx := setupApprovedTaskFixture(t, true)
		pusher := &stubGitPusher{}
		gh := &stubGitHubClient{}
		pub, _ := NewPublisher(fx.store, pusher, gh)

		// Wrong HeadSHA in request.
		_, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
			ProjectID:   fx.projectID,
			TaskID:      fx.taskID,
			TargetRepo:  "g-latam/fragua",
			HeadBranch:  "feat/fix",
			BaseBranch:  "main",
			Title:       "mismatch head",
			DiffSHA:     fx.diffSHA,
			HeadSHA:     "3333333333333333333333333333333333333333",
			DiffPayload: fx.diffPkg.Patch,
		})
		if !errors.Is(err, ErrPublishNotApproved) {
			t.Fatalf("head mismatch error = %v, want ErrPublishNotApproved", err)
		}

		// Wrong DiffSHA in request.
		_, err = pub.PublishAuthorizedPR(context.Background(), PublishRequest{
			ProjectID:   fx.projectID,
			TaskID:      fx.taskID,
			TargetRepo:  "g-latam/fragua",
			HeadBranch:  "feat/fix",
			BaseBranch:  "main",
			Title:       "mismatch diff",
			DiffSHA:     state.ComputeSHA256([]byte("other-diff")),
			HeadSHA:     fx.headSHA,
			DiffPayload: fx.diffPkg.Patch,
		})
		if !errors.Is(err, ErrPublishNotApproved) {
			t.Fatalf("diff mismatch error = %v, want ErrPublishNotApproved", err)
		}

		if len(pusher.calls) != 0 || len(gh.prCalls) != 0 {
			t.Errorf("side effects occurred on SHA mismatch")
		}
	})
}

func TestPublishAuthorizedPRRejectsSecretsBeforeSideEffects(t *testing.T) {
	fx := setupApprovedTaskFixture(t, true)
	pusher := &stubGitPusher{}
	gh := &stubGitHubClient{}
	pub, _ := NewPublisher(fx.store, pusher, gh)

	leakedSecret := "ghp_" + "9876543210abcdefABCDEF9876543210abcd"
	_, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
		ProjectID:   fx.projectID,
		TaskID:      fx.taskID,
		TargetRepo:  "g-latam/fragua",
		HeadBranch:  "feat/fix",
		BaseBranch:  "main",
		Title:       "secret in diff",
		DiffSHA:     fx.diffSHA,
		HeadSHA:     fx.headSHA,
		DiffPayload: "+const token = \"" + leakedSecret + "\"\n",
	})
	if !errors.Is(err, ErrSecretInDiff) {
		t.Fatalf("error = %v, want ErrSecretInDiff", err)
	}
	if strings.Contains(err.Error(), leakedSecret) {
		t.Errorf("error leaked secret: %q", err.Error())
	}
	if len(pusher.calls) != 0 || len(gh.prCalls) != 0 {
		t.Errorf("side effects occurred despite secret in diff")
	}

	task, _ := fx.store.GetTask(fx.projectID, fx.taskID)
	if len(task.Attempts[0].UncertainOps) != 0 {
		t.Errorf("expected no uncertain op recorded when blocked by secret scan")
	}
}

func TestPublishAuthorizedPRPreservesUncertainOpOnRemoteFailure(t *testing.T) {
	t.Run("push failure leaves uncertain op unknown", func(t *testing.T) {
		fx := setupApprovedTaskFixture(t, true)
		pusher := &stubGitPusher{
			onPush: func(ctx context.Context, req PushRequest) error {
				return errors.New("remote connection reset")
			},
		}
		gh := &stubGitHubClient{}
		pub, _ := NewPublisher(fx.store, pusher, gh)

		_, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
			ProjectID:   fx.projectID,
			TaskID:      fx.taskID,
			TargetRepo:  "g-latam/fragua",
			HeadBranch:  "feat/fix",
			BaseBranch:  "main",
			Title:       "push fail",
			DiffSHA:     fx.diffSHA,
			HeadSHA:     fx.headSHA,
			DiffPayload: fx.diffPkg.Patch,
		})
		if err == nil {
			t.Fatal("expected error when push fails")
		}
		if len(gh.prCalls) != 0 {
			t.Errorf("GitHub CreatePullRequest should not be called after push failure")
		}

		task, _ := fx.store.GetTask(fx.projectID, fx.taskID)
		if !task.Attempts[0].HasUnresolvedUncertainOps() {
			t.Errorf("expected unresolved uncertain op after push failure")
		}
		if task.CIStatus != state.CINotRun {
			t.Errorf("CIStatus = %q, want %q", task.CIStatus, state.CINotRun)
		}
		if task.AcceptanceStatus != state.AcceptancePending {
			t.Errorf("AcceptanceStatus = %q, want %q", task.AcceptanceStatus, state.AcceptancePending)
		}
	})

	t.Run("create PR failure leaves uncertain op unknown", func(t *testing.T) {
		fx := setupApprovedTaskFixture(t, true)
		pusher := &stubGitPusher{}
		gh := &stubGitHubClient{
			onCreatePR: func(ctx context.Context, req CreatePRRequest) (PullRequestRef, error) {
				return PullRequestRef{}, ErrGitHubUnavailable
			},
		}
		pub, _ := NewPublisher(fx.store, pusher, gh)

		_, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
			ProjectID:   fx.projectID,
			TaskID:      fx.taskID,
			TargetRepo:  "g-latam/fragua",
			HeadBranch:  "feat/fix",
			BaseBranch:  "main",
			Title:       "pr fail",
			DiffSHA:     fx.diffSHA,
			HeadSHA:     fx.headSHA,
			DiffPayload: fx.diffPkg.Patch,
		})
		if !errors.Is(err, ErrGitHubUnavailable) {
			t.Fatalf("error = %v, want ErrGitHubUnavailable", err)
		}

		task, _ := fx.store.GetTask(fx.projectID, fx.taskID)
		if !task.Attempts[0].HasUnresolvedUncertainOps() {
			t.Errorf("expected unresolved uncertain op after CreatePullRequest failure")
		}
		if task.CIStatus != state.CINotRun {
			t.Errorf("CIStatus = %q, want %q", task.CIStatus, state.CINotRun)
		}
		if len(task.Artifacts) != 0 {
			t.Errorf("expected zero artifacts on failed publish, got %d", len(task.Artifacts))
		}
	})
}

func TestAggregateCIStatusAllCases(t *testing.T) {
	tests := []struct {
		name   string
		checks []CheckRun
		want   state.CIStatus
	}{
		{
			name:   "zero checks is pending",
			checks: nil,
			want:   state.CIPending,
		},
		{
			name: "all completed with success neutral skipped is passed",
			checks: []CheckRun{
				{Name: "unit", Status: "completed", Conclusion: "success"},
				{Name: "lint", Status: "completed", Conclusion: "neutral"},
				{Name: "docs", Status: "completed", Conclusion: "skipped"},
			},
			want: state.CIPassed,
		},
		{
			name: "queued check with success is pending",
			checks: []CheckRun{
				{Name: "unit", Status: "completed", Conclusion: "success"},
				{Name: "e2e", Status: "queued", Conclusion: ""},
			},
			want: state.CIPending,
		},
		{
			name: "in_progress check is pending",
			checks: []CheckRun{
				{Name: "unit", Status: "in_progress", Conclusion: ""},
			},
			want: state.CIPending,
		},
		{
			name: "failure conclusion is failed",
			checks: []CheckRun{
				{Name: "unit", Status: "completed", Conclusion: "success"},
				{Name: "lint", Status: "completed", Conclusion: "failure"},
			},
			want: state.CIFailed,
		},
		{
			name: "timed_out conclusion is failed",
			checks: []CheckRun{
				{Name: "unit", Status: "completed", Conclusion: "timed_out"},
			},
			want: state.CIFailed,
		},
		{
			name: "cancelled conclusion is failed",
			checks: []CheckRun{
				{Name: "unit", Status: "completed", Conclusion: "cancelled"},
			},
			want: state.CIFailed,
		},
		{
			name: "failure beats in_progress",
			checks: []CheckRun{
				{Name: "unit", Status: "completed", Conclusion: "failure"},
				{Name: "e2e", Status: "in_progress", Conclusion: ""},
			},
			want: state.CIFailed,
		},
		{
			name: "action_required is error",
			checks: []CheckRun{
				{Name: "policy", Status: "completed", Conclusion: "action_required"},
			},
			want: state.CIError,
		},
		{
			name: "startup_failure is error",
			checks: []CheckRun{
				{Name: "workflow", Status: "completed", Conclusion: "startup_failure"},
			},
			want: state.CIError,
		},
		{
			name: "unknown conclusion fails closed to error",
			checks: []CheckRun{
				{Name: "weird", Status: "completed", Conclusion: "mystery"},
			},
			want: state.CIError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := AggregateCIStatus(tc.checks)
			if got != tc.want {
				t.Errorf("AggregateCIStatus() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCollectCIEvidenceAndLocalTestsNeverOverrideCI(t *testing.T) {
	t.Run("agent local passed report NEVER overrides failed GitHub CI", func(t *testing.T) {
		fx := setupApprovedTaskFixture(t, true)
		srv := newOfflineGitHubServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"total_count": 2,
				"check_runs": [
					{"id": 1, "name": "test", "status": "completed", "conclusion": "failure", "html_url": "https://github.com/g-latam/fragua/runs/1", "head_sha": "` + fx.headSHA + `"},
					{"id": 2, "name": "lint", "status": "completed", "conclusion": "success", "html_url": "https://github.com/g-latam/fragua/runs/2", "head_sha": "` + fx.headSHA + `"}
				]
			}`))
		}))

		ghClient, _ := NewHTTPGitHubClient(GitHubConfig{
			BaseURL:    srv.URL,
			Token:      "offline-tok",
			HTTPClient: srv.Client(),
		})
		pub, _ := NewPublisher(fx.store, &stubGitPusher{}, ghClient)

		ev, err := pub.CollectCIEvidence(context.Background(), CollectCIRequest{
			ProjectID:  fx.projectID,
			TaskID:     fx.taskID,
			TargetRepo: "g-latam/fragua",
			HeadSHA:    fx.headSHA,
			LocalTestReport: &LocalTestReport{
				Status:     "passed",
				Command:    "go test ./...",
				Summary:    "agent claims all local tests passed",
				ReportedBy: "agent",
			},
		})
		if err != nil {
			t.Fatalf("CollectCIEvidence() error: %v", err)
		}

		if ev.CIStatus != state.CIFailed {
			t.Fatalf("ev.CIStatus = %q, want %q (local tests must never override CI)", ev.CIStatus, state.CIFailed)
		}
		if ev.LocalTestReport == nil || ev.LocalTestReport.Status != "passed" || ev.LocalTestReport.Authoritative {
			t.Errorf("LocalTestReport should be recorded separately as non-authoritative: %+v", ev.LocalTestReport)
		}
		if !ev.Artifact.Redacted || ev.Artifact.Kind != "ci_evidence" {
			t.Errorf("unexpected CI artifact: %+v", ev.Artifact)
		}

		task, _ := fx.store.GetTask(fx.projectID, fx.taskID)
		if task.CIStatus != state.CIFailed {
			t.Errorf("persisted task.CIStatus = %q, want %q", task.CIStatus, state.CIFailed)
		}
		if task.ExecutionStatus != state.ExecutionRunning {
			t.Errorf("persisted ExecutionStatus mutated to %q, want %q", task.ExecutionStatus, state.ExecutionRunning)
		}
		if task.AcceptanceStatus != state.AcceptancePending {
			t.Errorf("persisted AcceptanceStatus mutated to %q, want %q", task.AcceptanceStatus, state.AcceptancePending)
		}
		if len(task.Artifacts) != 1 || task.Artifacts[0].Kind != "ci_evidence" || !task.Artifacts[0].Redacted {
			t.Errorf("unexpected task artifacts: %+v", task.Artifacts)
		}
	})

	t.Run("passed GitHub CI updates CIStatus to passed without touching AcceptanceStatus", func(t *testing.T) {
		fx := setupApprovedTaskFixture(t, true)
		gh := &stubGitHubClient{
			onChecks: func(ctx context.Context, owner, repo, sha string) (CommitChecks, error) {
				return CommitChecks{
					Owner:      owner,
					Repo:       repo,
					HeadSHA:    sha,
					TotalCount: 2,
					CheckRuns: []CheckRun{
						{ID: 10, Name: "go-test", Status: "completed", Conclusion: "success", HTMLURL: "https://github.com/g-latam/fragua/runs/10", HeadSHA: sha},
						{ID: 11, Name: "go-vet", Status: "completed", Conclusion: "skipped", HTMLURL: "https://github.com/g-latam/fragua/runs/11", HeadSHA: sha},
					},
				}, nil
			},
		}
		pub, _ := NewPublisher(fx.store, &stubGitPusher{}, gh)

		ev, err := pub.CollectCIEvidence(context.Background(), CollectCIRequest{
			ProjectID:  fx.projectID,
			TaskID:     fx.taskID,
			TargetRepo: "g-latam/fragua",
			HeadSHA:    fx.headSHA,
		})
		if err != nil {
			t.Fatalf("CollectCIEvidence() error: %v", err)
		}
		if ev.CIStatus != state.CIPassed {
			t.Fatalf("ev.CIStatus = %q, want %q", ev.CIStatus, state.CIPassed)
		}

		task, _ := fx.store.GetTask(fx.projectID, fx.taskID)
		if task.CIStatus != state.CIPassed {
			t.Errorf("task.CIStatus = %q, want %q", task.CIStatus, state.CIPassed)
		}
		if task.AcceptanceStatus != state.AcceptancePending {
			t.Errorf("task.AcceptanceStatus = %q, want %q (CI pass must never auto-accept)", task.AcceptanceStatus, state.AcceptancePending)
		}
		if task.ExecutionStatus != state.ExecutionRunning {
			t.Errorf("task.ExecutionStatus = %q, want %q", task.ExecutionStatus, state.ExecutionRunning)
		}
	})

	t.Run("zero GitHub checks stays pending even when agent reports local pass", func(t *testing.T) {
		fx := setupApprovedTaskFixture(t, true)
		gh := &stubGitHubClient{
			onChecks: func(ctx context.Context, owner, repo, sha string) (CommitChecks, error) {
				return CommitChecks{Owner: owner, Repo: repo, HeadSHA: sha, TotalCount: 0, CheckRuns: nil}, nil
			},
		}
		pub, _ := NewPublisher(fx.store, &stubGitPusher{}, gh)

		ev, err := pub.CollectCIEvidence(context.Background(), CollectCIRequest{
			ProjectID:       fx.projectID,
			TaskID:          fx.taskID,
			TargetRepo:      "g-latam/fragua",
			HeadSHA:         fx.headSHA,
			LocalTestReport: &LocalTestReport{Status: "passed", ReportedBy: "agent"},
		})
		if err != nil {
			t.Fatalf("CollectCIEvidence() error: %v", err)
		}
		if ev.CIStatus != state.CIPending {
			t.Fatalf("ev.CIStatus = %q, want %q", ev.CIStatus, state.CIPending)
		}
	})

	t.Run("rejects HeadSHA mismatch against task or returned check-runs", func(t *testing.T) {
		fx := setupApprovedTaskFixture(t, true)
		gh := &stubGitHubClient{
			onChecks: func(ctx context.Context, owner, repo, sha string) (CommitChecks, error) {
				return CommitChecks{
					Owner:      owner,
					Repo:       repo,
					HeadSHA:    sha,
					TotalCount: 1,
					CheckRuns: []CheckRun{
						{ID: 1, Name: "ci", Status: "completed", Conclusion: "success", HeadSHA: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"},
					},
				}, nil
			},
		}
		pub, _ := NewPublisher(fx.store, &stubGitPusher{}, gh)

		// 1. Mismatch in returned check-run HeadSHA.
		_, err := pub.CollectCIEvidence(context.Background(), CollectCIRequest{
			ProjectID:  fx.projectID,
			TaskID:     fx.taskID,
			TargetRepo: "g-latam/fragua",
			HeadSHA:    fx.headSHA,
		})
		if !errors.Is(err, ErrCheckSHAMismatch) {
			t.Fatalf("check-run SHA mismatch error = %v, want ErrCheckSHAMismatch", err)
		}

		// 2. Request HeadSHA differs from task's HeadSHA.
		_, err = pub.CollectCIEvidence(context.Background(), CollectCIRequest{
			ProjectID:  fx.projectID,
			TaskID:     fx.taskID,
			TargetRepo: "g-latam/fragua",
			HeadSHA:    "9999999999999999999999999999999999999999",
		})
		if !errors.Is(err, ErrCheckSHAMismatch) {
			t.Fatalf("task HeadSHA mismatch error = %v, want ErrCheckSHAMismatch", err)
		}

		task, _ := fx.store.GetTask(fx.projectID, fx.taskID)
		if task.CIStatus != state.CINotRun {
			t.Errorf("task.CIStatus mutated to %q on SHA mismatch, want %q", task.CIStatus, state.CINotRun)
		}
	})
}

func TestPublisherValidationAndUniqueArtifacts(t *testing.T) {
	fx := setupApprovedTaskFixture(t, true)
	pusher := &stubGitPusher{}
	gh := &stubGitHubClient{}

	if _, err := NewPublisher(nil, pusher, gh); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("nil store error = %v, want ErrInvalidRequest", err)
	}
	if _, err := NewPublisher(fx.store, nil, gh); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("nil pusher error = %v, want ErrInvalidRequest", err)
	}
	if _, err := NewPublisher(fx.store, pusher, nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("nil github error = %v, want ErrInvalidRequest", err)
	}

	fixedTime := time.Date(2026, 12, 15, 12, 30, 0, 0, time.UTC)
	pub, err := NewPublisher(fx.store, pusher, gh,
		WithClock(func() time.Time { return fixedTime }),
		WithActor("ci-publisher"),
	)
	if err != nil {
		t.Fatalf("NewPublisher(): %v", err)
	}

	// Missing diff payload and DiffPackage must fail closed.
	if _, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
		ProjectID:  fx.projectID,
		TaskID:     fx.taskID,
		TargetRepo: "g-latam/fragua",
		HeadBranch: "feat/no-diff",
		BaseBranch: "main",
		Title:      "missing diff",
		DiffSHA:    fx.diffSHA,
		HeadSHA:    fx.headSHA,
	}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("missing diff error = %v, want ErrInvalidRequest", err)
	}

	// Secret in PR body must fail closed.
	bodySecret := "sk-proj-0123456789abcdefABCDEF0123456789"
	if _, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
		ProjectID:   fx.projectID,
		TaskID:      fx.taskID,
		TargetRepo:  "g-latam/fragua",
		HeadBranch:  "feat/secret-body",
		BaseBranch:  "main",
		Title:       "clean title",
		Body:        "leaked " + bodySecret,
		DiffSHA:     fx.diffSHA,
		HeadSHA:     fx.headSHA,
		DiffPackage: &fx.diffPkg,
	}); !errors.Is(err, ErrSecretInDiff) || strings.Contains(err.Error(), bodySecret) {
		t.Fatalf("secret body error = %v, want ErrSecretInDiff without secret", err)
	}

	// Two consecutive CI polls produce distinct valid artifact IDs.
	gh.onChecks = func(ctx context.Context, owner, repo, sha string) (CommitChecks, error) {
		return CommitChecks{
			Owner:      owner,
			Repo:       repo,
			HeadSHA:    sha,
			TotalCount: 1,
			CheckRuns:  []CheckRun{{ID: 1, Name: "ci", Status: "queued", HeadSHA: sha}},
		}, nil
	}
	ev1, err := pub.CollectCIEvidence(context.Background(), CollectCIRequest{
		ProjectID: fx.projectID, TaskID: fx.taskID, TargetRepo: "g-latam/fragua", HeadSHA: fx.headSHA,
	})
	if err != nil {
		t.Fatalf("first CollectCIEvidence(): %v", err)
	}
	ev2, err := pub.CollectCIEvidence(context.Background(), CollectCIRequest{
		ProjectID: fx.projectID, TaskID: fx.taskID, TargetRepo: "g-latam/fragua", HeadSHA: fx.headSHA,
	})
	if err != nil {
		t.Fatalf("second CollectCIEvidence(): %v", err)
	}
	if ev1.Artifact.ID == ev2.Artifact.ID {
		t.Errorf("expected unique artifact IDs across CI polls, got duplicate %q", ev1.Artifact.ID)
	}
	if !ev1.CollectedAt.Equal(fixedTime) {
		t.Errorf("CollectedAt = %v, want %v", ev1.CollectedAt, fixedTime)
	}
}

func TestPublishAuthorizedPRBlocksBlindRetryWhileUncertainOpUnresolved(t *testing.T) {
	fx := setupApprovedTaskFixture(t, true)
	pusher := &stubGitPusher{}
	gh := &stubGitHubClient{
		onCreatePR: func(ctx context.Context, req CreatePRRequest) (PullRequestRef, error) {
			return PullRequestRef{}, ErrGitHubUnavailable
		},
	}
	pub, err := NewPublisher(fx.store, pusher, gh)
	if err != nil {
		t.Fatalf("NewPublisher(): %v", err)
	}

	req := PublishRequest{
		ProjectID:   fx.projectID,
		TaskID:      fx.taskID,
		TargetRepo:  "g-latam/fragua",
		HeadBranch:  "feat/uncertain-retry",
		BaseBranch:  "main",
		Title:       "fix: prevent duplicate PR",
		DiffSHA:     fx.diffSHA,
		HeadSHA:     fx.headSHA,
		DiffPayload: fx.diffPkg.Patch,
	}

	// First call pushes and fails ambiguously on CreatePullRequest -> publish-pr-1 left OutcomeUnknown.
	if _, err := pub.PublishAuthorizedPR(context.Background(), req); !errors.Is(err, ErrGitHubUnavailable) {
		t.Fatalf("first PublishAuthorizedPR() err = %v, want ErrGitHubUnavailable", err)
	}
	if len(pusher.calls) != 1 || len(gh.prCalls) != 1 {
		t.Fatalf("after first attempt: pusher=%d github=%d, want 1/1", len(pusher.calls), len(gh.prCalls))
	}

	// Blind retry before human reconciliation MUST fail closed with ZERO extra pushes or PR calls.
	gh.onCreatePR = nil
	_, retryErr := pub.PublishAuthorizedPR(context.Background(), req)
	if !errors.Is(retryErr, ErrPublishReconciliationRequired) || !errors.Is(retryErr, state.ErrUnresolvedUncertainOp) {
		t.Fatalf("blind retry err = %v, want ErrPublishReconciliationRequired wrapping state.ErrUnresolvedUncertainOp", retryErr)
	}
	if len(pusher.calls) != 1 || len(gh.prCalls) != 1 {
		t.Fatalf("blind retry triggered duplicate side effects: pusher=%d github=%d, want 1/1", len(pusher.calls), len(gh.prCalls))
	}

	// Once human confirms the PR was NOT created remotely, a subsequent publish succeeds cleanly.
	if _, err := fx.store.ResolveUncertainOp(
		fx.projectID, fx.taskID, fx.attemptID, "publish-pr-1",
		state.OutcomeConfirmedNotApplied, "human verified no remote PR exists", "human-reviewer",
	); err != nil {
		t.Fatalf("ResolveUncertainOp(): %v", err)
	}
	res, err := pub.PublishAuthorizedPR(context.Background(), req)
	if err != nil {
		t.Fatalf("PublishAuthorizedPR() after human resolution err = %v", err)
	}
	if res.PR.Number != 1 || len(pusher.calls) != 2 || len(gh.prCalls) != 2 {
		t.Fatalf("unexpected post-resolution result: res=%+v pusher=%d github=%d", res, len(pusher.calls), len(gh.prCalls))
	}
}

func TestPublisherAllowedReposFailClosed(t *testing.T) {
	fx := setupApprovedTaskFixture(t, true)
	pusher := &stubGitPusher{}
	gh := &stubGitHubClient{}

	if _, err := NewPublisher(fx.store, pusher, gh, WithAllowedRepos("not-a-valid-repo")); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("NewPublisher(invalid allowlist) err = %v, want ErrInvalidRequest", err)
	}

	pub, err := NewPublisher(fx.store, pusher, gh, WithAllowedRepos("g-latam/fragua"))
	if err != nil {
		t.Fatalf("NewPublisher(): %v", err)
	}

	_, err = pub.PublishAuthorizedPR(context.Background(), PublishRequest{
		ProjectID:   fx.projectID,
		TaskID:      fx.taskID,
		AttemptID:   fx.attemptID,
		TargetRepo:  "other-org/unauthorized-repo",
		HeadBranch:  "feat/authorized-branch",
		BaseBranch:  "main",
		Title:       "fix: unauthorized repo attempt",
		DiffSHA:     fx.diffSHA,
		HeadSHA:     fx.headSHA,
		DiffPayload: fx.diffPkg.Patch,
	})
	if !errors.Is(err, ErrUnauthorizedRepo) {
		t.Fatalf("PublishAuthorizedPR(unauthorized repo) err = %v, want ErrUnauthorizedRepo", err)
	}
	if len(pusher.calls) != 0 || len(gh.prCalls) != 0 {
		t.Fatalf("unauthorized repo triggered side effects: pusher=%d github=%d", len(pusher.calls), len(gh.prCalls))
	}

	_, err = pub.CollectCIEvidence(context.Background(), CollectCIRequest{
		ProjectID:  fx.projectID,
		TaskID:     fx.taskID,
		TargetRepo: "other-org/unauthorized-repo",
		HeadSHA:    fx.headSHA,
	})
	if !errors.Is(err, ErrUnauthorizedRepo) {
		t.Fatalf("CollectCIEvidence(unauthorized repo) err = %v, want ErrUnauthorizedRepo", err)
	}
	if len(gh.checkCalls) != 0 {
		t.Fatalf("unauthorized repo triggered GitHub checks call: %d", len(gh.checkCalls))
	}

	// Authorized repo succeeds (case-insensitive match).
	res, err := pub.PublishAuthorizedPR(context.Background(), PublishRequest{
		ProjectID:   fx.projectID,
		TaskID:      fx.taskID,
		AttemptID:   fx.attemptID,
		TargetRepo:  "G-Latam/Fragua",
		HeadBranch:  "feat/authorized-branch",
		BaseBranch:  "main",
		Title:       "fix: authorized repo",
		DiffSHA:     fx.diffSHA,
		HeadSHA:     fx.headSHA,
		DiffPayload: fx.diffPkg.Patch,
	})
	if err != nil {
		t.Fatalf("PublishAuthorizedPR(authorized repo) unexpected error: %v", err)
	}
	if res.PR.Number != 1 {
		t.Fatalf("unexpected PR ref: %+v", res.PR)
	}
}
