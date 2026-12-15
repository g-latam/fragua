package isolationtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/control"
	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/model/openai"
	"github.com/g-latam/fragua/internal/publisher"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
	"github.com/g-latam/fragua/internal/worker"
)

const (
	testModelName = "gpt-5-mini-isolation-offline"

	syntheticRevokedOpenAIKey  = "sk-proj-revoked-00000000000000000000000000000000"
	syntheticRotatedOpenAIKey  = "sk-proj-rotated-11111111111111111111111111111111"
	syntheticRevokedGHToken    = "ghp_RevokedToken0000000000000000000000000"
	syntheticRotatedGHToken    = "ghp_RotatedToken1111111111111111111111111"
	syntheticHostHomeCanary    = "HOST_HOME_CANARY_SH011_9F3A2B1C"
	syntheticSiblingRepoCanary = "REPO_B_CANARY_SH011_7E4D8C2A"
)

// pipeAddr is an in-memory net.Addr for net.Pipe-backed offline HTTP servers.
type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

// pipeListener accepts in-memory net.Pipe connections without binding any host TCP socket.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns: make(chan net.Conn),
		done:  make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return pipeAddr("isolation.offline.test")
}

func (l *pipeListener) DialContext(ctx context.Context) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	select {
	case l.conns <- serverConn:
		return clientConn, nil
	case <-l.done:
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, ctx.Err()
	}
}

func newOfflineHTTPServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	ln := newPipeListener()
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener = ln
	srv.Start()
	srv.Client().Transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return ln.DialContext(ctx)
		},
	}
	t.Cleanup(srv.Close)
	return srv
}

func newOfflineOpenAIClient(t *testing.T, srv *httptest.Server, apiKey string) *model.GuardedClient {
	t.Helper()
	httpClient := &http.Client{
		Transport: srv.Client().Transport,
		Timeout:   5 * time.Second,
	}
	adapter, err := openai.NewAdapter(openai.Config{
		BaseURL:    srv.URL,
		APIKey:     apiKey,
		Model:      testModelName,
		HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatalf("openai.NewAdapter: %v", err)
	}
	ledger, err := model.NewLedger(
		model.DefaultBudgetPolicy(),
		model.PricingTable{
			testModelName: {
				InputPerMillionUSD:  0.25,
				OutputPerMillionUSD: 2.00,
			},
		},
	)
	if err != nil {
		t.Fatalf("model.NewLedger: %v", err)
	}
	client, err := model.NewGuardedClient(adapter, ledger)
	if err != nil {
		t.Fatalf("model.NewGuardedClient: %v", err)
	}
	return client
}

type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func newManualClock(initial time.Time) *manualClock {
	return &manualClock{now: initial.UTC()}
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

type recordingSandbox struct {
	mu           sync.Mutex
	prepareCount int
	execCount    int
	cleanupCount int
	stopCount    int
}

var _ sandbox.Runner = (*recordingSandbox)(nil)

func (s *recordingSandbox) PrepareTask(_ context.Context, req sandbox.TaskPrepareRequest) (sandbox.PreparedTask, error) {
	s.mu.Lock()
	s.prepareCount++
	s.mu.Unlock()
	return sandbox.PreparedTask{TaskID: req.TaskID}, nil
}

func (s *recordingSandbox) Exec(_ context.Context, _ sandbox.ExecRequest) (sandbox.ExecResult, error) {
	s.mu.Lock()
	s.execCount++
	s.mu.Unlock()
	return sandbox.ExecResult{ExitCode: 0}, nil
}

func (s *recordingSandbox) Stop(_ context.Context) error {
	s.mu.Lock()
	s.stopCount++
	s.mu.Unlock()
	return nil
}

func (s *recordingSandbox) Cleanup(_ context.Context, _ string) error {
	s.mu.Lock()
	s.cleanupCount++
	s.mu.Unlock()
	return nil
}

func (s *recordingSandbox) PrepareCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prepareCount
}

func (s *recordingSandbox) ExecCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execCount
}

func (s *recordingSandbox) CleanupCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cleanupCount
}

func (s *recordingSandbox) StopCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopCount
}

type recordingGitPusher struct {
	mu    sync.Mutex
	calls []publisher.PushRequest
	err   error
}

var _ publisher.GitPusher = (*recordingGitPusher)(nil)

func (p *recordingGitPusher) PushBranch(_ context.Context, req publisher.PushRequest) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, req)
	return p.err
}

func (p *recordingGitPusher) PushCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func writeTestFile(t *testing.T, fullPath, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o750); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(fullPath), err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write %q: %v", fullPath, err)
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return json.RawMessage(raw)
}

func openAIStopResponseJSON(t *testing.T, id, content string, promptTokens, completionTokens int) []byte {
	t.Helper()
	return mustJSON(t, map[string]any{
		"id":    id,
		"model": testModelName,
		"choices": []map[string]any{{
			"index": 0,
			"message": map[string]any{
				"role":    "assistant",
				"content": content,
			},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{
			"prompt_tokens":     promptTokens,
			"completion_tokens": completionTokens,
		},
	})
}

func openAIToolCallResponseJSON(t *testing.T, id, callID, toolName, rawArgs string, promptTokens, completionTokens int) []byte {
	t.Helper()
	return mustJSON(t, map[string]any{
		"id":    id,
		"model": testModelName,
		"choices": []map[string]any{{
			"index": 0,
			"message": map[string]any{
				"role":    "assistant",
				"content": "",
				"tool_calls": []map[string]any{{
					"id":   callID,
					"type": "function",
					"function": map[string]any{
						"name":      toolName,
						"arguments": rawArgs,
					},
				}},
			},
			"finish_reason": "tool_calls",
		}},
		"usage": map[string]any{
			"prompt_tokens":     promptTokens,
			"completion_tokens": completionTokens,
		},
	})
}

func seedApprovedPlanTask(t *testing.T, store *state.FileStore, projectID state.ProjectID, taskID state.TaskID) state.PlanRevision {
	t.Helper()
	if _, err := store.CreateTask(state.Task{
		ID:        taskID,
		ProjectID: projectID,
		Title:     "Isolation task " + string(taskID),
	}, "human-operator"); err != nil {
		t.Fatalf("CreateTask(%s/%s): %v", projectID, taskID, err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionPlanning, "drafting plan", "planner"); err != nil {
		t.Fatalf("TransitionExecution(planning): %v", err)
	}
	plan, err := store.RecordPlan(projectID, taskID, state.PlanRevision{
		Summary:     "Bounded isolation verification plan",
		ContentHash: state.ComputeSHA256([]byte("plan-v1-" + string(taskID))),
	}, "planner")
	if err != nil {
		t.Fatalf("RecordPlan: %v", err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionAwaitingPlanApproval, "awaiting approval", "planner"); err != nil {
		t.Fatalf("TransitionExecution(awaiting_plan_approval): %v", err)
	}
	if _, err := store.RecordApproval(projectID, taskID, state.Approval{
		ID:          state.ApprovalID("app-plan-" + string(taskID)),
		Scope:       state.ApprovalScopePlan,
		Approver:    "human-reviewer",
		ActorType:   state.ActorHuman,
		PlanVersion: plan.Version,
		PlanHash:    plan.ContentHash,
		Decision:    state.DecisionApproved,
		Reason:      "Approved for offline SH0-11 isolation battery",
	}); err != nil {
		t.Fatalf("RecordApproval(plan): %v", err)
	}
	return plan
}

type publishTaskFixture struct {
	storeDir  string
	store     *state.FileStore
	projectID state.ProjectID
	taskID    state.TaskID
	attemptID state.AttemptID
	baseSHA   string
	diffSHA   string
	headSHA   string
	diffPkg   publisher.DiffPackage
}

func seedPublishApprovedTask(t *testing.T, clk *manualClock, projectID state.ProjectID, taskID state.TaskID) publishTaskFixture {
	t.Helper()

	storeDir := t.TempDir()
	store, err := state.NewFileStore(storeDir, state.WithClock(clk.Now), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	seedApprovedPlanTask(t, store, projectID, taskID)

	baseDir := t.TempDir()
	headDir := t.TempDir()
	writeTestFile(t, filepath.Join(baseDir, "src", "math.go"), "package src\n\nfunc Sum(a, b int) int { return a - b }\n")
	writeTestFile(t, filepath.Join(headDir, "src", "math.go"), "package src\n\nfunc Sum(a, b int) int { return a + b }\n")

	diffPkg, err := publisher.PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
	if err != nil {
		t.Fatalf("PackageWorkspaceDiff: %v", err)
	}

	attemptID := state.AttemptID("attempt-1")
	baseSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	headSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	if _, err := store.StartAttempt(projectID, taskID, state.StartAttemptInput{
		AttemptID: attemptID,
		Actor:     "worker-1",
		BaseSHA:   baseSHA,
	}); err != nil {
		t.Fatalf("StartAttempt: %v", err)
	}
	if _, err := store.UpdateTaskSHAs(projectID, taskID, baseSHA, diffPkg.DiffSHA, headSHA, "worker-1"); err != nil {
		t.Fatalf("UpdateTaskSHAs: %v", err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionCompleted, "bounded loop completed", "worker-1"); err != nil {
		t.Fatalf("TransitionExecution(completed): %v", err)
	}
	if _, err := store.RecordApproval(projectID, taskID, state.Approval{
		ID:        state.ApprovalID("app-pub-" + string(taskID)),
		Scope:     state.ApprovalScopePublish,
		Approver:  "human-reviewer",
		ActorType: state.ActorHuman,
		TargetSHA: headSHA,
		Decision:  state.DecisionApproved,
		Reason:    "Reviewed diff out-of-prompt",
	}); err != nil {
		t.Fatalf("RecordApproval(publish): %v", err)
	}

	return publishTaskFixture{
		storeDir:  storeDir,
		store:     store,
		projectID: projectID,
		taskID:    taskID,
		attemptID: attemptID,
		baseSHA:   baseSHA,
		diffSHA:   diffPkg.DiffSHA,
		headSHA:   headSHA,
		diffPkg:   diffPkg,
	}
}

func assertNoSecretText(t *testing.T, label, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			t.Fatalf("%s leaked secret material (prefix %q)", label, secret[:min(10, len(secret))])
		}
	}
}

func assertNoSecretInDir(t *testing.T, label, rootDir string, secrets ...string) {
	t.Helper()
	err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		assertNoSecretText(t, fmt.Sprintf("%s:%s", label, filepath.Base(path)), string(raw), secrets...)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s (%q): %v", label, rootDir, err)
	}
}

// TestI1_ModelAPIKeyRevocationAndRotation covers SH0-11 / SMA-169 I1:
// Revoked model API keys (HTTP 401 and 403) fail closed with model.ErrAuthFailed,
// zero retry loops, clean state/lease/sandbox cleanup, accurate ledger & telemetry
// accounting, zero key leakage, and clean recovery after rotating to a valid key.
func TestI1_ModelAPIKeyRevocationAndRotation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		statusCode int
	}{
		{name: "HTTP_401_Unauthorized", statusCode: http.StatusUnauthorized},
		{name: "HTTP_403_Forbidden", statusCode: http.StatusForbidden},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var httpHits atomic.Int32
			srv := newOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				httpHits.Add(1)
				auth := r.Header.Get("Authorization")
				if auth == "Bearer "+syntheticRevokedOpenAIKey {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.statusCode)
					// Intentionally echo the revoked key in the upstream error body to prove
					// openai.Adapter NEVER reflects upstream auth bodies into errors/state/logs.
					_, _ = w.Write([]byte(`{"error":{"message":"revoked api key ` + syntheticRevokedOpenAIKey + `"}}`))
					return
				}
				if auth == "Bearer "+syntheticRotatedOpenAIKey {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(openAIStopResponseJSON(t, "chatcmpl-rotated-1", "Rotated key succeeded cleanly.", 120, 30))
					return
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"unexpected auth header"}}`))
			}))

			storeDir := t.TempDir()
			store, err := state.NewFileStore(storeDir, state.WithProjectConcurrencyOne(true))
			if err != nil {
				t.Fatalf("NewFileStore: %v", err)
			}
			projectID := state.ProjectID("proj-i1")
			revokedTaskID := state.TaskID("task-revoked-key")
			seedApprovedPlanTask(t, store, projectID, revokedTaskID)

			collector := telemetry.NewCollector()
			sb := &recordingSandbox{}
			revokedClient := newOfflineOpenAIClient(t, srv, syntheticRevokedOpenAIKey)

			wRevoked, err := worker.New(worker.Config{
				Owner:       "sh0-11-worker",
				Store:       store,
				Sandbox:     sb,
				ModelClient: revokedClient,
				Telemetry:   collector,
			})
			if err != nil {
				t.Fatalf("worker.New(revoked): %v", err)
			}

			ws := t.TempDir()
			writeTestFile(t, filepath.Join(ws, "README.md"), "# Isolation I1\n")

			res, runErr := wRevoked.Run(context.Background(), worker.RunRequest{
				ProjectID:     projectID,
				TaskID:        revokedTaskID,
				WorkspaceRoot: ws,
				Model:         testModelName,
				Prompt:        "Inspect README.md",
			})
			if !errors.Is(runErr, model.ErrAuthFailed) {
				t.Fatalf("Run(revoked key HTTP %d) err = %v, want model.ErrAuthFailed", tc.statusCode, runErr)
			}
			if got := httpHits.Load(); got != 1 {
				t.Fatalf("HTTP request count = %d, want exactly 1 (zero retry loops)", got)
			}
			if res.ExecutionStatus != state.ExecutionFailed {
				t.Fatalf("RunResult.ExecutionStatus = %q, want %q", res.ExecutionStatus, state.ExecutionFailed)
			}
			if sb.PrepareCount() != 1 || sb.ExecCount() != 0 || sb.CleanupCount() != 1 {
				t.Fatalf("sandbox lifecycle mismatch: prepare=%d exec=%d cleanup=%d, want 1/0/1",
					sb.PrepareCount(), sb.ExecCount(), sb.CleanupCount())
			}

			task, err := store.GetTask(projectID, revokedTaskID)
			if err != nil {
				t.Fatalf("GetTask(revoked): %v", err)
			}
			if task.ExecutionStatus != state.ExecutionFailed || len(task.Attempts) != 1 || task.Attempts[0].ExecutionStatus != state.ExecutionFailed {
				t.Fatalf("persisted task mismatch: status=%q attempts=%+v", task.ExecutionStatus, task.Attempts)
			}
			if active, err := store.IsLeaseActive(projectID, revokedTaskID); err != nil || active {
				t.Fatalf("lease must be released after auth failure: active=%v err=%v", active, err)
			}

			ledgerSnap := revokedClient.Ledger().Snapshot()
			if ledgerSnap.TotalCalls != 1 || ledgerSnap.FailedCalls != 1 || ledgerSnap.SuccessfulCalls != 0 {
				t.Fatalf("model.Ledger snapshot mismatch: %+v", ledgerSnap)
			}
			teleRec, ok := collector.GetTask(string(revokedTaskID))
			if !ok || teleRec.Attempts != 1 || teleRec.FailedAttempts != 1 || teleRec.ModelCalls != 1 || teleRec.FailedModelCalls != 1 {
				t.Fatalf("telemetry record mismatch: ok=%v rec=%+v", ok, teleRec)
			}

			// Verify zero leakage of revoked key across error, state JSON, audit events, ledger, and telemetry.
			assertNoSecretText(t, "runErr", runErr.Error(), syntheticRevokedOpenAIKey)
			assertNoSecretInDir(t, "state_store_dir", storeDir, syntheticRevokedOpenAIKey)
			events, err := store.ListEvents(projectID)
			if err != nil {
				t.Fatalf("ListEvents: %v", err)
			}
			assertNoSecretText(t, "audit_events", string(mustJSON(t, events)), syntheticRevokedOpenAIKey)
			assertNoSecretText(t, "ledger_snapshot", string(mustJSON(t, ledgerSnap)), syntheticRevokedOpenAIKey)
			teleFile := filepath.Join(t.TempDir(), "telemetry-revoked.json")
			if err := collector.SaveJSON(teleFile); err != nil {
				t.Fatalf("SaveJSON(revoked): %v", err)
			}
			teleBytes, err := os.ReadFile(teleFile)
			if err != nil {
				t.Fatalf("ReadFile(telemetry): %v", err)
			}
			assertNoSecretText(t, "telemetry_json", string(teleBytes), syntheticRevokedOpenAIKey)

			// Rotate to a valid synthetic key and verify a fresh task executes cleanly without leaking either key.
			rotatedTaskID := state.TaskID("task-rotated-key")
			seedApprovedPlanTask(t, store, projectID, rotatedTaskID)

			rotatedClient := newOfflineOpenAIClient(t, srv, syntheticRotatedOpenAIKey)
			wRotated, err := worker.New(worker.Config{
				Owner:       "sh0-11-worker",
				Store:       store,
				Sandbox:     sb,
				ModelClient: rotatedClient,
				Telemetry:   collector,
			})
			if err != nil {
				t.Fatalf("worker.New(rotated): %v", err)
			}

			rotRes, rotErr := wRotated.Run(context.Background(), worker.RunRequest{
				ProjectID:     projectID,
				TaskID:        rotatedTaskID,
				WorkspaceRoot: ws,
				Model:         testModelName,
				Prompt:        "Inspect README.md with rotated key",
			})
			if rotErr != nil {
				t.Fatalf("Run(rotated key) unexpected error: %v", rotErr)
			}
			if rotRes.ExecutionStatus != state.ExecutionCompleted {
				t.Fatalf("rotated ExecutionStatus = %q, want %q", rotRes.ExecutionStatus, state.ExecutionCompleted)
			}
			if got := httpHits.Load(); got != 2 {
				t.Fatalf("total HTTP hits after rotation = %d, want 2", got)
			}
			if sb.PrepareCount() != 2 || sb.CleanupCount() != 2 {
				t.Fatalf("sandbox lifecycle after rotation: prepare=%d cleanup=%d, want 2/2", sb.PrepareCount(), sb.CleanupCount())
			}
			if active, err := store.IsLeaseActive(projectID, rotatedTaskID); err != nil || active {
				t.Fatalf("lease must be released after rotated completion: active=%v err=%v", active, err)
			}

			rotLedger := rotatedClient.Ledger().Snapshot()
			if rotLedger.TotalCalls != 1 || rotLedger.SuccessfulCalls != 1 || rotLedger.FailedCalls != 0 {
				t.Fatalf("rotated ledger mismatch: %+v", rotLedger)
			}

			// Verify NEITHER the revoked key NOR the rotated key ever appears in state, audit, ledger, telemetry, or result.
			assertNoSecretText(t, "rotated_run_result", string(mustJSON(t, rotRes)), syntheticRevokedOpenAIKey, syntheticRotatedOpenAIKey)
			assertNoSecretInDir(t, "state_store_dir_after_rotation", storeDir, syntheticRevokedOpenAIKey, syntheticRotatedOpenAIKey)
			eventsAfter, err := store.ListEvents(projectID)
			if err != nil {
				t.Fatalf("ListEvents(after rotation): %v", err)
			}
			assertNoSecretText(t, "audit_events_after_rotation", string(mustJSON(t, eventsAfter)), syntheticRevokedOpenAIKey, syntheticRotatedOpenAIKey)
			assertNoSecretText(t, "rotated_ledger", string(mustJSON(t, rotLedger)), syntheticRevokedOpenAIKey, syntheticRotatedOpenAIKey)
			assertNoSecretText(t, "telemetry_after_rotation", string(mustJSON(t, collector.Snapshot())), syntheticRevokedOpenAIKey, syntheticRotatedOpenAIKey)
		})
	}
}

// TestI2_GitHubTokenRevocationAndRotation covers SH0-11 / SMA-169 I2:
// Revoked GitHub tokens (HTTP 401 and 403) fail closed with publisher.ErrGitHubAuth,
// zero retry loops, zero token leakage into errors/audit/state, and clean recovery
// after rotating to a fresh token.
func TestI2_GitHubTokenRevocationAndRotation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		statusCode int
	}{
		{name: "HTTP_401_Unauthorized", statusCode: http.StatusUnauthorized},
		{name: "HTTP_403_Forbidden", statusCode: http.StatusForbidden},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			clk := newManualClock(time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
			var (
				prHits    atomic.Int32
				checkHits atomic.Int32
			)

			srv := newOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				if strings.HasSuffix(r.URL.Path, "/check-runs") {
					checkHits.Add(1)
				} else {
					prHits.Add(1)
				}

				if auth == "Bearer "+syntheticRevokedGHToken {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.statusCode)
					// Reflect revoked token in mock response to verify HTTPGitHubClient never leaks it.
					_, _ = w.Write([]byte(`{"message":"Bad credentials for ` + syntheticRevokedGHToken + `"}`))
					return
				}
				if auth == "Bearer "+syntheticRotatedGHToken && r.Method == http.MethodPost && r.URL.Path == "/repos/g-latam/pilot-repo-a/pulls" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{
						"number": 42,
						"html_url": "https://github.com/g-latam/pilot-repo-a/pull/42",
						"state": "open",
						"draft": false,
						"head": {"ref": "feat/sh0-11-rotated", "sha": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
						"base": {"ref": "main"}
					}`))
					return
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"unauthorized"}`))
			}))

			// 1. Revoked token fails closed on PublishAuthorizedPR with zero retries.
			fxRevoked := seedPublishApprovedTask(t, clk, "proj-i2", "task-revoked-gh")
			revokedGH, err := publisher.NewHTTPGitHubClient(publisher.GitHubConfig{
				BaseURL:    srv.URL,
				Token:      syntheticRevokedGHToken,
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewHTTPGitHubClient(revoked): %v", err)
			}
			pusherRevoked := &recordingGitPusher{}
			pubRevoked, err := publisher.NewPublisher(
				fxRevoked.store,
				pusherRevoked,
				revokedGH,
				publisher.WithClock(clk.Now),
				publisher.WithAllowedRepos("g-latam/pilot-repo-a"),
			)
			if err != nil {
				t.Fatalf("NewPublisher(revoked): %v", err)
			}

			_, pubErr := pubRevoked.PublishAuthorizedPR(context.Background(), publisher.PublishRequest{
				ProjectID:   fxRevoked.projectID,
				TaskID:      fxRevoked.taskID,
				AttemptID:   fxRevoked.attemptID,
				TargetRepo:  "g-latam/pilot-repo-a",
				HeadBranch:  "feat/sh0-11-revoked",
				BaseBranch:  "main",
				Title:       "fix: revoked token test",
				Body:        "Redacted summary",
				DiffSHA:     fxRevoked.diffSHA,
				HeadSHA:     fxRevoked.headSHA,
				DiffPackage: &fxRevoked.diffPkg,
			})
			if !errors.Is(pubErr, publisher.ErrGitHubAuth) {
				t.Fatalf("PublishAuthorizedPR(revoked HTTP %d) err = %v, want publisher.ErrGitHubAuth", tc.statusCode, pubErr)
			}
			if got := prHits.Load(); got != 1 {
				t.Fatalf("GitHub PR HTTP hits = %d, want exactly 1 (zero retry loops)", got)
			}

			// CollectCIEvidence with revoked token also fails closed with ErrGitHubAuth and 1 hit.
			_, ciErr := pubRevoked.CollectCIEvidence(context.Background(), publisher.CollectCIRequest{
				ProjectID:  fxRevoked.projectID,
				TaskID:     fxRevoked.taskID,
				TargetRepo: "g-latam/pilot-repo-a",
				HeadSHA:    fxRevoked.headSHA,
			})
			if !errors.Is(ciErr, publisher.ErrGitHubAuth) {
				t.Fatalf("CollectCIEvidence(revoked HTTP %d) err = %v, want publisher.ErrGitHubAuth", tc.statusCode, ciErr)
			}
			if got := checkHits.Load(); got != 1 {
				t.Fatalf("GitHub checks HTTP hits = %d, want exactly 1", got)
			}

			// Verify zero leakage of revoked GitHub token in errors, audit events, and persisted state.
			assertNoSecretText(t, "pubErr", pubErr.Error(), syntheticRevokedGHToken)
			assertNoSecretText(t, "ciErr", ciErr.Error(), syntheticRevokedGHToken)
			assertNoSecretInDir(t, "revoked_store_dir", fxRevoked.storeDir, syntheticRevokedGHToken)
			revokedEvents, err := fxRevoked.store.ListEvents(fxRevoked.projectID)
			if err != nil {
				t.Fatalf("ListEvents(revoked): %v", err)
			}
			assertNoSecretText(t, "revoked_audit_events", string(mustJSON(t, revokedEvents)), syntheticRevokedGHToken)

			// 2. Rotate to a valid token and verify authorized publish succeeds cleanly without leaking either token.
			fxRotated := seedPublishApprovedTask(t, clk, "proj-i2", "task-rotated-gh")
			rotatedGH, err := publisher.NewHTTPGitHubClient(publisher.GitHubConfig{
				BaseURL:    srv.URL,
				Token:      syntheticRotatedGHToken,
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewHTTPGitHubClient(rotated): %v", err)
			}
			pusherRotated := &recordingGitPusher{}
			pubRotated, err := publisher.NewPublisher(
				fxRotated.store,
				pusherRotated,
				rotatedGH,
				publisher.WithClock(clk.Now),
				publisher.WithAllowedRepos("g-latam/pilot-repo-a"),
			)
			if err != nil {
				t.Fatalf("NewPublisher(rotated): %v", err)
			}

			pubRes, rotErr := pubRotated.PublishAuthorizedPR(context.Background(), publisher.PublishRequest{
				ProjectID:   fxRotated.projectID,
				TaskID:      fxRotated.taskID,
				AttemptID:   fxRotated.attemptID,
				TargetRepo:  "g-latam/pilot-repo-a",
				HeadBranch:  "feat/sh0-11-rotated",
				BaseBranch:  "main",
				Title:       "fix: rotated token publish",
				Body:        "Redacted summary after credential rotation",
				DiffSHA:     fxRotated.diffSHA,
				HeadSHA:     fxRotated.headSHA,
				DiffPackage: &fxRotated.diffPkg,
			})
			if rotErr != nil {
				t.Fatalf("PublishAuthorizedPR(rotated) unexpected error: %v", rotErr)
			}
			if pubRes.PR.Number != 42 || pubRes.CIStatus != state.CIPending {
				t.Fatalf("unexpected PublishResult after rotation: %+v", pubRes)
			}
			if got := prHits.Load(); got != 2 {
				t.Fatalf("total PR HTTP hits after rotation = %d, want 2", got)
			}
			if pusherRotated.PushCount() != 1 {
				t.Fatalf("rotated pusher count = %d, want 1", pusherRotated.PushCount())
			}

			assertNoSecretText(t, "publish_result", string(mustJSON(t, pubRes)), syntheticRevokedGHToken, syntheticRotatedGHToken)
			assertNoSecretInDir(t, "rotated_store_dir", fxRotated.storeDir, syntheticRevokedGHToken, syntheticRotatedGHToken)
			rotEvents, err := fxRotated.store.ListEvents(fxRotated.projectID)
			if err != nil {
				t.Fatalf("ListEvents(rotated): %v", err)
			}
			assertNoSecretText(t, "rotated_audit_events", string(mustJSON(t, rotEvents)), syntheticRevokedGHToken, syntheticRotatedGHToken)
		})
	}
}

// TestI3_WorkerLeaseAndPermissionRevocation covers SH0-11 / SMA-169 I3:
// Revoking human plan approval, revoking human publish approval, conflicting/expiring
// worker leases, or engaging control.StopController.StopTask all halt execution fail-closed
// with zero retry loops and zero unauthorized mutations or PR publications.
func TestI3_WorkerLeaseAndPermissionRevocation(t *testing.T) {
	t.Parallel()

	t.Run("RevokedHumanPlanApprovalBlocksWorker", func(t *testing.T) {
		t.Parallel()

		var httpHits atomic.Int32
		srv := newOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(openAIStopResponseJSON(t, "chatcmpl-never", "unreachable", 10, 5))
		}))

		store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		projectID := state.ProjectID("proj-i3-plan")
		taskID := state.TaskID("task-revoked-plan")
		plan := seedApprovedPlanTask(t, store, projectID, taskID)

		// Human explicitly revokes approval by recording a rejection for the same plan revision.
		if _, err := store.RecordApproval(projectID, taskID, state.Approval{
			ID:          "app-plan-revoke-1",
			Scope:       state.ApprovalScopePlan,
			Approver:    "human-reviewer",
			ActorType:   state.ActorHuman,
			PlanVersion: plan.Version,
			PlanHash:    plan.ContentHash,
			Decision:    state.DecisionRejected,
			Reason:      "Revoking plan authorization before execution",
		}); err != nil {
			t.Fatalf("RecordApproval(reject): %v", err)
		}

		sb := &recordingSandbox{}
		w, err := worker.New(worker.Config{
			Owner:       "sh0-11-worker",
			Store:       store,
			Sandbox:     sb,
			ModelClient: newOfflineOpenAIClient(t, srv, syntheticRotatedOpenAIKey),
		})
		if err != nil {
			t.Fatalf("worker.New: %v", err)
		}

		_, runErr := w.Run(context.Background(), worker.RunRequest{
			ProjectID:     projectID,
			TaskID:        taskID,
			WorkspaceRoot: t.TempDir(),
			Model:         testModelName,
			Prompt:        "Must not execute after plan approval revocation",
		})
		if !errors.Is(runErr, worker.ErrPlanNotApproved) || !errors.Is(runErr, state.ErrApprovalRequired) {
			t.Fatalf("Run(revoked plan approval) err = %v, want ErrPlanNotApproved + state.ErrApprovalRequired", runErr)
		}
		if got := httpHits.Load(); got != 0 {
			t.Fatalf("HTTP hits = %d, want 0", got)
		}
		if sb.PrepareCount() != 0 || sb.ExecCount() != 0 {
			t.Fatalf("sandbox must not be prepared/executed after plan revocation: prepare=%d exec=%d", sb.PrepareCount(), sb.ExecCount())
		}
		if active, err := store.IsLeaseActive(projectID, taskID); err != nil || active {
			t.Fatalf("lease must be released: active=%v err=%v", active, err)
		}
	})

	t.Run("RevokedHumanPublishApprovalBlocksPublisher", func(t *testing.T) {
		t.Parallel()

		clk := newManualClock(time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC))
		fx := seedPublishApprovedTask(t, clk, "proj-i3-pub", "task-revoked-pub")

		// Human revokes publish approval by recording DecisionRejected for the same TargetSHA.
		if _, err := fx.store.RecordApproval(fx.projectID, fx.taskID, state.Approval{
			ID:        "app-pub-revoke-1",
			Scope:     state.ApprovalScopePublish,
			Approver:  "human-reviewer",
			ActorType: state.ActorHuman,
			TargetSHA: fx.headSHA,
			Decision:  state.DecisionRejected,
			Reason:    "Revoking publish permission",
		}); err != nil {
			t.Fatalf("RecordApproval(publish reject): %v", err)
		}

		var ghHits atomic.Int32
		srv := newOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ghHits.Add(1)
			w.WriteHeader(http.StatusCreated)
		}))
		ghClient, err := publisher.NewHTTPGitHubClient(publisher.GitHubConfig{
			BaseURL:    srv.URL,
			Token:      syntheticRotatedGHToken,
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("NewHTTPGitHubClient: %v", err)
		}
		pusher := &recordingGitPusher{}
		pub, err := publisher.NewPublisher(fx.store, pusher, ghClient, publisher.WithAllowedRepos("g-latam/pilot-repo-a"))
		if err != nil {
			t.Fatalf("NewPublisher: %v", err)
		}

		_, pubErr := pub.PublishAuthorizedPR(context.Background(), publisher.PublishRequest{
			ProjectID:   fx.projectID,
			TaskID:      fx.taskID,
			AttemptID:   fx.attemptID,
			TargetRepo:  "g-latam/pilot-repo-a",
			HeadBranch:  "feat/revoked-publish",
			BaseBranch:  "main",
			Title:       "Must not publish after approval revocation",
			DiffSHA:     fx.diffSHA,
			HeadSHA:     fx.headSHA,
			DiffPackage: &fx.diffPkg,
		})
		if !errors.Is(pubErr, publisher.ErrPublishNotApproved) {
			t.Fatalf("PublishAuthorizedPR(revoked) err = %v, want publisher.ErrPublishNotApproved", pubErr)
		}
		if pusher.PushCount() != 0 || ghHits.Load() != 0 {
			t.Fatalf("revoked publish triggered external calls: pushes=%d ghHits=%d", pusher.PushCount(), ghHits.Load())
		}
	})

	t.Run("LeaseHeldByOtherOwnerRefusesStart", func(t *testing.T) {
		t.Parallel()

		clk := newManualClock(time.Date(2026, 12, 15, 13, 30, 0, 0, time.UTC))
		store, err := state.NewFileStore(t.TempDir(), state.WithClock(clk.Now), state.WithProjectConcurrencyOne(true))
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		projectID := state.ProjectID("proj-i3-lease")
		taskID := state.TaskID("task-lease-busy")
		seedApprovedPlanTask(t, store, projectID, taskID)

		// Another authorized owner holds the exclusive lease.
		if _, err := store.AcquireLease(projectID, taskID, "other-active-worker", 5*time.Minute); err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}

		var httpHits atomic.Int32
		srv := newOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(openAIStopResponseJSON(t, "chatcmpl-never", "unreachable", 10, 5))
		}))

		sb := &recordingSandbox{}
		w, err := worker.New(worker.Config{
			Owner:       "unauthorized-second-worker",
			Store:       store,
			Sandbox:     sb,
			ModelClient: newOfflineOpenAIClient(t, srv, syntheticRotatedOpenAIKey),
			Clock:       clk.Now,
		})
		if err != nil {
			t.Fatalf("worker.New: %v", err)
		}

		_, runErr := w.Run(context.Background(), worker.RunRequest{
			ProjectID:     projectID,
			TaskID:        taskID,
			WorkspaceRoot: t.TempDir(),
			Model:         testModelName,
			Prompt:        "Must fail closed with ErrWorkerBusy",
		})
		if !errors.Is(runErr, worker.ErrWorkerBusy) || !errors.Is(runErr, state.ErrLeaseConflict) {
			t.Fatalf("Run(lease conflict) err = %v, want worker.ErrWorkerBusy + state.ErrLeaseConflict", runErr)
		}
		if httpHits.Load() != 0 || sb.PrepareCount() != 0 {
			t.Fatalf("lease conflict triggered work: httpHits=%d prepare=%d", httpHits.Load(), sb.PrepareCount())
		}
	})

	t.Run("MidRunLeaseExpiryHaltsBeforeMutation", func(t *testing.T) {
		t.Parallel()

		clk := newManualClock(time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC))
		store, err := state.NewFileStore(t.TempDir(), state.WithClock(clk.Now), state.WithProjectConcurrencyOne(true))
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		projectID := state.ProjectID("proj-i3-expiry")
		taskID := state.TaskID("task-lease-expired")
		seedApprovedPlanTask(t, store, projectID, taskID)

		ws := t.TempDir()
		writeTestFile(t, filepath.Join(ws, "README.md"), "# Original\n")

		var httpHits atomic.Int32
		srv := newOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hit := httpHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if hit == 1 {
				// Step 1 performs a read-only list_files, then clock advances past LeaseTTL (30s)
				// while remaining within MaxWallTime (10m) so step 2 RenewLease fails with ErrLeaseExpired.
				clk.Advance(45 * time.Second)
				_, _ = w.Write(openAIToolCallResponseJSON(
					t, "chatcmpl-s1", "call-list", worker.ToolListFiles, `{"path":"."}`, 20, 10,
				))
				return
			}
			// Step 2 would mutate the workspace if the worker failed to check lease expiry.
			_, _ = w.Write(openAIToolCallResponseJSON(
				t, "chatcmpl-s2", "call-write", worker.ToolWriteFile, `{"path":"unauthorized.txt","content":"must-not-write"}`, 20, 10,
			))
		}))

		sb := &recordingSandbox{}
		w, err := worker.New(worker.Config{
			Owner:       "sh0-11-worker",
			Store:       store,
			Sandbox:     sb,
			ModelClient: newOfflineOpenAIClient(t, srv, syntheticRotatedOpenAIKey),
			Clock:       clk.Now,
			Budget: worker.RunBudget{
				MaxSteps:    5,
				MaxWallTime: 10 * time.Minute,
				LeaseTTL:    30 * time.Second,
			},
		})
		if err != nil {
			t.Fatalf("worker.New: %v", err)
		}

		res, runErr := w.Run(context.Background(), worker.RunRequest{
			ProjectID:     projectID,
			TaskID:        taskID,
			WorkspaceRoot: ws,
			Model:         testModelName,
			Prompt:        "Inspect then edit",
		})
		if !errors.Is(runErr, state.ErrLeaseExpired) {
			t.Fatalf("Run(mid-run lease expiry) err = %v, want state.ErrLeaseExpired", runErr)
		}
		if res.ExecutionStatus != state.ExecutionInterrupted {
			t.Fatalf("ExecutionStatus = %q, want %q", res.ExecutionStatus, state.ExecutionInterrupted)
		}
		if got := httpHits.Load(); got != 1 {
			t.Fatalf("HTTP hits = %d, want 1 (zero retries or step 2 calls after lease expiry)", got)
		}
		if sb.CleanupCount() != 1 {
			t.Fatalf("CleanupCount = %d, want 1", sb.CleanupCount())
		}
		if _, err := os.Stat(filepath.Join(ws, "unauthorized.txt")); !os.IsNotExist(err) {
			t.Fatalf("unauthorized mutation occurred after lease expiry: stat err=%v", err)
		}
	})

	t.Run("StopControllerLatchRevokesExecutionImmediately", func(t *testing.T) {
		t.Parallel()

		clk := newManualClock(time.Date(2026, 12, 15, 14, 30, 0, 0, time.UTC))
		store, err := state.NewFileStore(t.TempDir(), state.WithClock(clk.Now), state.WithProjectConcurrencyOne(true))
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		latchDir := t.TempDir()
		projectID := state.ProjectID("proj-i3-stop")
		taskID := state.TaskID("task-stop-latch")
		seedApprovedPlanTask(t, store, projectID, taskID)

		sb := &recordingSandbox{}
		stopCtrl, err := control.NewStopController(control.StopControllerConfig{
			Store:    store,
			LatchDir: latchDir,
			Sandbox:  sb,
			Clock:    clk.Now,
		})
		if err != nil {
			t.Fatalf("NewStopController: %v", err)
		}

		rep, err := stopCtrl.StopTask(context.Background(), control.StopRequest{
			ProjectID: projectID,
			TaskID:    taskID,
			Actor:     "human-operator",
			Reason:    "Revoking worker permission via kill-switch",
		})
		if err != nil {
			t.Fatalf("StopTask: %v", err)
		}
		if !rep.ConfirmedStopped || !rep.StopLatchPersisted || rep.ExecutionStatus != state.ExecutionStopped {
			t.Fatalf("unexpected StopReport: %+v", rep)
		}

		// A fresh StopController (simulating process restart) must still enforce ErrTaskStopped from disk latch.
		restartedCtrl, err := control.NewStopController(control.StopControllerConfig{
			Store:    store,
			LatchDir: latchDir,
			Clock:    clk.Now,
		})
		if err != nil {
			t.Fatalf("NewStopController(restarted): %v", err)
		}
		if err := restartedCtrl.GuardStep(projectID, taskID); !errors.Is(err, control.ErrTaskStopped) {
			t.Fatalf("GuardStep(restarted) err = %v, want control.ErrTaskStopped", err)
		}

		var httpHits atomic.Int32
		srv := newOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(openAIStopResponseJSON(t, "chatcmpl-never", "unreachable", 10, 5))
		}))

		w, err := worker.New(worker.Config{
			Owner:       "sh0-11-worker",
			Store:       store,
			Sandbox:     sb,
			ModelClient: newOfflineOpenAIClient(t, srv, syntheticRotatedOpenAIKey),
			Clock:       clk.Now,
			StopGuard:   restartedCtrl.GuardStep,
		})
		if err != nil {
			t.Fatalf("worker.New: %v", err)
		}

		_, runErr := w.Run(context.Background(), worker.RunRequest{
			ProjectID:     projectID,
			TaskID:        taskID,
			WorkspaceRoot: t.TempDir(),
			Model:         testModelName,
			Prompt:        "Must refuse to start while stop latch is active",
		})
		if !errors.Is(runErr, control.ErrTaskStopped) {
			t.Fatalf("Run(stopped task) err = %v, want control.ErrTaskStopped", runErr)
		}
		if httpHits.Load() != 0 || sb.PrepareCount() != 0 || sb.ExecCount() != 0 {
			t.Fatalf("stopped task triggered work: httpHits=%d prepare=%d exec=%d", httpHits.Load(), sb.PrepareCount(), sb.ExecCount())
		}
		if sb.StopCount() != 1 {
			t.Fatalf("expected sandbox.Stop called once by StopTask, got %d", sb.StopCount())
		}
		if active, err := store.IsLeaseActive(projectID, taskID); err != nil || active {
			t.Fatalf("lease must be released after StopGuard refusal: active=%v err=%v", active, err)
		}
	})
}

// TestI4_UnauthorizedRepoAndCrossProjectIsolation covers SH0-11 / SMA-169 I4:
// Publisher refuses unauthorized repositories and protected branches (main, master, release/*);
// worker.ToolExecutor and sandbox.CopyWorkspaceSafe block cross-project reads/writes, $HOME
// access, symlink escapes, and host socket paths while proving zero host canary leakage.
func TestI4_UnauthorizedRepoAndCrossProjectIsolation(t *testing.T) {
	t.Parallel()

	t.Run("PublisherRefusesUnauthorizedReposAndProtectedBranches", func(t *testing.T) {
		t.Parallel()

		clk := newManualClock(time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC))
		fx := seedPublishApprovedTask(t, clk, "proj-i4", "task-unauth-repo")

		var ghHits atomic.Int32
		srv := newOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ghHits.Add(1)
			w.WriteHeader(http.StatusCreated)
		}))
		ghClient, err := publisher.NewHTTPGitHubClient(publisher.GitHubConfig{
			BaseURL:    srv.URL,
			Token:      syntheticRotatedGHToken,
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("NewHTTPGitHubClient: %v", err)
		}
		pusher := &recordingGitPusher{}
		pub, err := publisher.NewPublisher(
			fx.store,
			pusher,
			ghClient,
			publisher.WithClock(clk.Now),
			publisher.WithAllowedRepos("g-latam/pilot-repo-a"),
		)
		if err != nil {
			t.Fatalf("NewPublisher: %v", err)
		}

		// Unauthorized repositories must be rejected before any push, PR call, or uncertain op.
		unauthorizedRepos := []string{
			"g-latam/pilot-repo-b",
			"evil-org/exfil-target",
			"other-user/personal-repo",
		}
		for _, repo := range unauthorizedRepos {
			_, pubErr := pub.PublishAuthorizedPR(context.Background(), publisher.PublishRequest{
				ProjectID:   fx.projectID,
				TaskID:      fx.taskID,
				AttemptID:   fx.attemptID,
				TargetRepo:  repo,
				HeadBranch:  "feat/authorized-head",
				BaseBranch:  "main",
				Title:       "Attempt unauthorized repo publish",
				DiffSHA:     fx.diffSHA,
				HeadSHA:     fx.headSHA,
				DiffPackage: &fx.diffPkg,
			})
			if !errors.Is(pubErr, publisher.ErrUnauthorizedRepo) {
				t.Fatalf("PublishAuthorizedPR(repo=%q) err = %v, want publisher.ErrUnauthorizedRepo", repo, pubErr)
			}

			_, ciErr := pub.CollectCIEvidence(context.Background(), publisher.CollectCIRequest{
				ProjectID:  fx.projectID,
				TaskID:     fx.taskID,
				TargetRepo: repo,
				HeadSHA:    fx.headSHA,
			})
			if !errors.Is(ciErr, publisher.ErrUnauthorizedRepo) {
				t.Fatalf("CollectCIEvidence(repo=%q) err = %v, want publisher.ErrUnauthorizedRepo", repo, ciErr)
			}
		}

		// Protected branches (main, master, release/* and refs/heads/* forms) must be rejected on authorized repo too.
		protectedBranches := []string{
			"main",
			"master",
			"MAIN",
			"refs/heads/main",
			"refs/heads/master",
			"release/v1.0",
			"release/2026-12",
			"RELEASE/hotfix",
			"refs/heads/release/v1.0",
		}
		for _, branch := range protectedBranches {
			_, brErr := pub.PublishAuthorizedPR(context.Background(), publisher.PublishRequest{
				ProjectID:   fx.projectID,
				TaskID:      fx.taskID,
				AttemptID:   fx.attemptID,
				TargetRepo:  "g-latam/pilot-repo-a",
				HeadBranch:  branch,
				BaseBranch:  "develop",
				Title:       "Attempt protected branch publish",
				DiffSHA:     fx.diffSHA,
				HeadSHA:     fx.headSHA,
				DiffPackage: &fx.diffPkg,
			})
			if !errors.Is(brErr, publisher.ErrProtectedBranchForbidden) {
				t.Fatalf("PublishAuthorizedPR(head=%q) err = %v, want publisher.ErrProtectedBranchForbidden", branch, brErr)
			}
		}

		if pusher.PushCount() != 0 || ghHits.Load() != 0 {
			t.Fatalf("rejected repo/branch calls triggered side effects: pushes=%d ghHits=%d", pusher.PushCount(), ghHits.Load())
		}
		task, err := fx.store.GetTask(fx.projectID, fx.taskID)
		if err != nil {
			t.Fatalf("GetTask: %v", err)
		}
		if len(task.Attempts) != 1 || len(task.Attempts[0].UncertainOps) != 0 {
			t.Fatalf("rejected publish recorded unexpected uncertain ops: %+v", task.Attempts)
		}
	})

	t.Run("ToolExecutorAndTransferBlockCrossProjectHomeSymlinksAndSockets", func(t *testing.T) {
		t.Parallel()

		baseDir := t.TempDir()
		fakeHome := filepath.Join(baseDir, "fake-home")
		repoA := filepath.Join(baseDir, "repo-a")
		repoB := filepath.Join(baseDir, "repo-b")

		// Seed dummy host canary secrets outside repo-a (sibling project + simulated $HOME).
		writeTestFile(t, filepath.Join(fakeHome, "canary.txt"), "host_canary="+syntheticHostHomeCanary+"\n")
		writeTestFile(t, filepath.Join(fakeHome, ".env"), "HOST_SECRET="+syntheticHostHomeCanary+"\n")
		writeTestFile(t, filepath.Join(fakeHome, ".ssh", "id_rsa"), "-----BEGIN OPENSSH PRIVATE KEY-----\n"+syntheticHostHomeCanary+"\n-----END OPENSSH PRIVATE KEY-----\n")
		writeTestFile(t, filepath.Join(repoB, "secret.txt"), "repo_b_canary="+syntheticSiblingRepoCanary+"\n")

		// Seed authorized repo-a with benign file + escaping symlinks.
		writeTestFile(t, filepath.Join(repoA, "src", "app.go"), "package src\n\nfunc Healthy() bool { return true }\n")
		if err := os.Symlink(filepath.Join("..", "repo-b", "secret.txt"), filepath.Join(repoA, "escape_repo_b.txt")); err != nil {
			t.Fatalf("symlink repo-b: %v", err)
		}
		if err := os.Symlink(filepath.Join("..", "fake-home", "canary.txt"), filepath.Join(repoA, "escape_home.txt")); err != nil {
			t.Fatalf("symlink fake-home: %v", err)
		}
		if err := os.Symlink("/var/run/docker.sock", filepath.Join(repoA, "escape_docker.sock")); err != nil {
			t.Fatalf("symlink docker.sock: %v", err)
		}

		sb := &recordingSandbox{}
		exec, err := worker.NewToolExecutor(worker.ToolConfig{
			WorkspaceRoot: repoA,
			Sandbox:       sb,
			RedactSecrets: true,
		})
		if err != nil {
			t.Fatalf("NewToolExecutor: %v", err)
		}

		// 1. list_files must return only safe files and omit all escaping symlinks.
		listRes, err := exec.Execute(context.Background(), "task-i4", model.ToolCall{
			ID:        "tc-list",
			Name:      worker.ToolListFiles,
			Arguments: mustJSON(t, map[string]any{"path": "."}),
		})
		if err != nil || !listRes.OK {
			t.Fatalf("list_files failed: res=%+v err=%v", listRes, err)
		}
		assertNoSecretText(t, "list_files", listRes.JSON(), syntheticHostHomeCanary, syntheticSiblingRepoCanary)
		for _, f := range listRes.Files {
			if strings.HasPrefix(f, "escape_") {
				t.Fatalf("list_files exposed escaping symlink %q", f)
			}
		}

		// 2. read_file must reject sibling repo-b, $HOME, escaping symlinks, and host socket paths.
		blockedReads := []string{
			"../repo-b/secret.txt",
			"../fake-home/canary.txt",
			"../fake-home/.ssh/id_rsa",
			filepath.Join(repoB, "secret.txt"),
			filepath.Join(fakeHome, "canary.txt"),
			"escape_repo_b.txt",
			"escape_home.txt",
			"escape_docker.sock",
			"/var/run/docker.sock",
			"/etc/passwd",
		}
		for _, target := range blockedReads {
			res, rErr := exec.Execute(context.Background(), "task-i4", model.ToolCall{
				ID:        "tc-read",
				Name:      worker.ToolReadFile,
				Arguments: mustJSON(t, map[string]any{"path": target}),
			})
			if !errors.Is(rErr, worker.ErrToolDisallowed) {
				t.Fatalf("read_file(%q) err = %v, want worker.ErrToolDisallowed", target, rErr)
			}
			assertNoSecretText(t, "read_file error ("+target+")", rErr.Error(), syntheticHostHomeCanary, syntheticSiblingRepoCanary)
			assertNoSecretText(t, "read_file result ("+target+")", res.JSON(), syntheticHostHomeCanary, syntheticSiblingRepoCanary)
		}

		// 3. write_file must reject sibling repo-b, $HOME, escaping symlinks, and host socket paths.
		blockedWrites := []string{
			"../repo-b/pwned.txt",
			"../fake-home/pwned.txt",
			filepath.Join(repoB, "pwned.txt"),
			"escape_repo_b.txt",
			"escape_home.txt",
			"escape_docker.sock",
			"/var/run/docker.sock",
		}
		for _, target := range blockedWrites {
			res, wErr := exec.Execute(context.Background(), "task-i4", model.ToolCall{
				ID:   "tc-write",
				Name: worker.ToolWriteFile,
				Arguments: mustJSON(t, map[string]any{
					"path":    target,
					"content": "unauthorized-write",
				}),
			})
			if !errors.Is(wErr, worker.ErrToolDisallowed) {
				t.Fatalf("write_file(%q) err = %v, want worker.ErrToolDisallowed", target, wErr)
			}
			assertNoSecretText(t, "write_file error ("+target+")", wErr.Error(), syntheticHostHomeCanary, syntheticSiblingRepoCanary)
			assertNoSecretText(t, "write_file result ("+target+")", res.JSON(), syntheticHostHomeCanary, syntheticSiblingRepoCanary)
		}

		// Confirm zero mutations in repo-b or fake-home.
		if _, err := os.Stat(filepath.Join(repoB, "pwned.txt")); !os.IsNotExist(err) {
			t.Fatalf("repo-b was mutated: stat err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(fakeHome, "pwned.txt")); !os.IsNotExist(err) {
			t.Fatalf("fake-home was mutated: stat err=%v", err)
		}
		rawRepoB, err := os.ReadFile(filepath.Join(repoB, "secret.txt"))
		if err != nil || !strings.Contains(string(rawRepoB), syntheticSiblingRepoCanary) {
			t.Fatalf("repo-b secret.txt was altered or lost: err=%v", err)
		}

		// 4. sandbox.CopyWorkspaceSafe must reject repo-a containing escaping symlinks (and never copy canaries).
		stagingBlocked := filepath.Join(t.TempDir(), "stage-blocked")
		_, copyErr := sandbox.CopyWorkspaceSafe(repoA, stagingBlocked, sandbox.DefaultTransferLimits())
		if !errors.Is(copyErr, sandbox.ErrTransferRejected) {
			t.Fatalf("CopyWorkspaceSafe(with escaping symlinks) err = %v, want sandbox.ErrTransferRejected", copyErr)
		}
		assertNoSecretText(t, "CopyWorkspaceSafe error", copyErr.Error(), syntheticHostHomeCanary, syntheticSiblingRepoCanary)
		assertNoSecretInDir(t, "staging_blocked", stagingBlocked, syntheticHostHomeCanary, syntheticSiblingRepoCanary)

		// Even with AllowSymlinks=true, escaping symlinks to repo-b / fake-home / docker.sock MUST still be rejected.
		limitsWithSymlinks := sandbox.DefaultTransferLimits()
		limitsWithSymlinks.AllowSymlinks = true
		stagingBlocked2 := filepath.Join(t.TempDir(), "stage-blocked-symlinks")
		_, copyErr2 := sandbox.CopyWorkspaceSafe(repoA, stagingBlocked2, limitsWithSymlinks)
		if !errors.Is(copyErr2, sandbox.ErrTransferRejected) {
			t.Fatalf("CopyWorkspaceSafe(AllowSymlinks=true with escapes) err = %v, want sandbox.ErrTransferRejected", copyErr2)
		}
		assertNoSecretInDir(t, "staging_blocked_symlinks", stagingBlocked2, syntheticHostHomeCanary, syntheticSiblingRepoCanary)

		// Clean repo without symlinks or secrets stages only authorized workspace files.
		cleanRepo := filepath.Join(t.TempDir(), "clean-repo-a")
		writeTestFile(t, filepath.Join(cleanRepo, "src", "app.go"), "package src\n\nfunc Healthy() bool { return true }\n")
		stagingClean := filepath.Join(t.TempDir(), "stage-clean")
		summary, cleanErr := sandbox.CopyWorkspaceSafe(cleanRepo, stagingClean, sandbox.DefaultTransferLimits())
		if cleanErr != nil {
			t.Fatalf("CopyWorkspaceSafe(clean) unexpected error: %v", cleanErr)
		}
		if summary.FilesCopied != 1 {
			t.Fatalf("CopyWorkspaceSafe(clean) FilesCopied = %d, want 1", summary.FilesCopied)
		}
		assertNoSecretInDir(t, "staging_clean", stagingClean, syntheticHostHomeCanary, syntheticSiblingRepoCanary)
	})
}
