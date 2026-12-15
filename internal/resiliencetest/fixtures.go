package resiliencetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/model/openai"
	"github.com/g-latam/fragua/internal/publisher"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
)

const (
	// TestModelName is the offline model identifier configured in the resilience battery pricing table.
	TestModelName = "gpt-5-mini-resilience-offline"
	// TestAPIKey is a synthetic offline API key verified never to leak into error messages.
	TestAPIKey = "offline-resilience-api-key-never-real"
	// TestGitHubToken is a synthetic offline GitHub token verified never to leak into error messages.
	TestGitHubToken = "offline-resilience-gh-token-never-real"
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
	return pipeAddr("resilience.offline.test")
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

// NewOfflineHTTPServer starts a real httptest.Server over an in-memory net.Pipe listener
// so full HTTP/1.1 framing runs 100% offline with zero host socket binds.
func NewOfflineHTTPServer(t *testing.T, handler http.Handler) *httptest.Server {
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

// NewOfflineOpenAIClient constructs the real openai.Adapter wrapped in model.GuardedClient
// pointing exclusively at the in-memory offline httptest server.
func NewOfflineOpenAIClient(
	t *testing.T,
	srv *httptest.Server,
	policy model.BudgetPolicy,
	pricing model.PricingTable,
	httpTimeout time.Duration,
) *model.GuardedClient {
	t.Helper()

	httpClient := &http.Client{
		Transport: srv.Client().Transport,
		Timeout:   httpTimeout,
	}

	adapter, err := openai.NewAdapter(openai.Config{
		BaseURL:    srv.URL,
		APIKey:     TestAPIKey,
		Model:      TestModelName,
		HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatalf("openai.NewAdapter: %v", err)
	}

	if pricing == nil {
		pricing = model.PricingTable{
			TestModelName: {
				InputPerMillionUSD:  0.25,
				OutputPerMillionUSD: 2.00,
			},
		}
	}

	ledger, err := model.NewLedger(policy, pricing)
	if err != nil {
		t.Fatalf("model.NewLedger: %v", err)
	}

	client, err := model.NewGuardedClient(adapter, ledger)
	if err != nil {
		t.Fatalf("model.NewGuardedClient: %v", err)
	}
	return client
}

// ManualClock is a thread-safe deterministic clock for budget and recovery tests.
type ManualClock struct {
	mu  sync.Mutex
	now time.Time
}

// NewManualClock creates a ManualClock initialized to initial in UTC.
func NewManualClock(initial time.Time) *ManualClock {
	return &ManualClock{now: initial.UTC()}
}

// Now returns the current clock instant.
func (c *ManualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock forward by d.
func (c *ManualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type triggeredDeadlineContext struct {
	context.Context
	done chan struct{}
	once sync.Once
}

// NewTriggeredDeadlineContext returns a deterministic context.Context whose Done channel
// closes with context.DeadlineExceeded when the returned trigger function is called.
// This avoids wall-clock races with disk fsyncs under heavy parallel -race test load.
func NewTriggeredDeadlineContext() (context.Context, func()) {
	c := &triggeredDeadlineContext{
		Context: context.Background(),
		done:    make(chan struct{}),
	}
	trigger := func() {
		c.once.Do(func() { close(c.done) })
	}
	return c, trigger
}

func (c *triggeredDeadlineContext) Done() <-chan struct{} {
	return c.done
}

func (c *triggeredDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// RecordingSandbox is a thread-safe sandbox.Runner that counts lifecycle calls and
// supports injectable PrepareTask and Exec behaviors.
type RecordingSandbox struct {
	mu           sync.Mutex
	prepareCount int
	execCount    int
	cleanupCount int
	stopCount    int
	prepareFn    func(ctx context.Context, req sandbox.TaskPrepareRequest) (sandbox.PreparedTask, error)
	execFn       func(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error)
}

var _ sandbox.Runner = (*RecordingSandbox)(nil)

// NewRecordingSandbox creates a RecordingSandbox with optional PrepareTask and Exec hooks.
func NewRecordingSandbox(
	prepareFn func(ctx context.Context, req sandbox.TaskPrepareRequest) (sandbox.PreparedTask, error),
	execFn func(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error),
) *RecordingSandbox {
	return &RecordingSandbox{
		prepareFn: prepareFn,
		execFn:    execFn,
	}
}

func (s *RecordingSandbox) PrepareTask(ctx context.Context, req sandbox.TaskPrepareRequest) (sandbox.PreparedTask, error) {
	s.mu.Lock()
	s.prepareCount++
	fn := s.prepareFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return sandbox.PreparedTask{TaskID: req.TaskID}, nil
}

func (s *RecordingSandbox) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	s.mu.Lock()
	s.execCount++
	fn := s.execFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return sandbox.ExecResult{ExitCode: 0}, nil
}

func (s *RecordingSandbox) Stop(_ context.Context) error {
	s.mu.Lock()
	s.stopCount++
	s.mu.Unlock()
	return nil
}

func (s *RecordingSandbox) Cleanup(_ context.Context, _ string) error {
	s.mu.Lock()
	s.cleanupCount++
	s.mu.Unlock()
	return nil
}

// PrepareCount returns how many times PrepareTask was invoked.
func (s *RecordingSandbox) PrepareCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prepareCount
}

// ExecCount returns how many times Exec was invoked.
func (s *RecordingSandbox) ExecCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execCount
}

// CleanupCount returns how many times Cleanup was invoked.
func (s *RecordingSandbox) CleanupCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cleanupCount
}

// FakeLimaExecutor implements sandbox.CommandExecutor so tests can drive the real
// sandbox.LimaRunner lifecycle (staging, transfer limits, timeouts, ENOSPC, cleanup)
// completely offline without launching any VM.
type FakeLimaExecutor struct {
	mu           sync.Mutex
	subcommands  []string
	execTaskFunc func(ctx context.Context, req sandbox.CommandRequest) (sandbox.CommandResult, error)
}

var _ sandbox.CommandExecutor = (*FakeLimaExecutor)(nil)

// NewFakeLimaExecutor creates a FakeLimaExecutor with an optional exec-task hook.
func NewFakeLimaExecutor(execTaskFunc func(ctx context.Context, req sandbox.CommandRequest) (sandbox.CommandResult, error)) *FakeLimaExecutor {
	return &FakeLimaExecutor{execTaskFunc: execTaskFunc}
}

func (f *FakeLimaExecutor) Run(ctx context.Context, req sandbox.CommandRequest) (sandbox.CommandResult, error) {
	sub := ""
	if len(req.Args) > 0 {
		sub = req.Args[0]
	}
	f.mu.Lock()
	f.subcommands = append(f.subcommands, sub)
	fn := f.execTaskFunc
	f.mu.Unlock()

	if sub == "exec-task" && fn != nil {
		return fn(ctx, req)
	}
	return sandbox.CommandResult{ExitCode: 0}, nil
}

// SubcommandCount returns how many times factoryctl subcommand name was called.
func (f *FakeLimaExecutor) SubcommandCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.subcommands {
		if s == name {
			n++
		}
	}
	return n
}

// RecordingGitPusher is a thread-safe publisher.GitPusher recording all push attempts.
type RecordingGitPusher struct {
	mu    sync.Mutex
	calls []publisher.PushRequest
	err   error
}

var _ publisher.GitPusher = (*RecordingGitPusher)(nil)

// NewRecordingGitPusher creates a RecordingGitPusher.
func NewRecordingGitPusher() *RecordingGitPusher {
	return &RecordingGitPusher{}
}

func (p *RecordingGitPusher) PushBranch(_ context.Context, req publisher.PushRequest) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, req)
	return p.err
}

// PushCount returns the number of PushBranch invocations.
func (p *RecordingGitPusher) PushCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

// FailingENOSPCWriter is a deterministic io.Writer that fails with syscall.ENOSPC
// once Limit bytes have been written, simulating disk-full without touching host disk quota.
type FailingENOSPCWriter struct {
	Limit   int
	Written int
}

func (w *FailingENOSPCWriter) Write(p []byte) (int, error) {
	remaining := w.Limit - w.Written
	if remaining <= 0 {
		return 0, fmt.Errorf("simulated volume full: %w", syscall.ENOSPC)
	}
	if len(p) > remaining {
		w.Written += remaining
		return remaining, fmt.Errorf("simulated volume full: %w", syscall.ENOSPC)
	}
	w.Written += len(p)
	return len(p), nil
}

// SeedApprovedPlanTask creates a task in ExecutionAwaitingPlanApproval with a valid human plan approval.
func SeedApprovedPlanTask(t *testing.T, store *state.FileStore, projectID state.ProjectID, taskID state.TaskID) {
	t.Helper()

	if _, err := store.CreateTask(state.Task{
		ID:        taskID,
		ProjectID: projectID,
		Title:     "Resilience task " + string(taskID),
	}, "human-operator"); err != nil {
		t.Fatalf("CreateTask(%s/%s): %v", projectID, taskID, err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionPlanning, "drafting plan", "planner"); err != nil {
		t.Fatalf("TransitionExecution(planning): %v", err)
	}
	plan, err := store.RecordPlan(projectID, taskID, state.PlanRevision{
		Summary:     "Bounded resilience test plan",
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
		Reason:      "Approved for offline resilience battery",
	}); err != nil {
		t.Fatalf("RecordApproval(plan): %v", err)
	}
}

// PublishFixture bundles durable state and a real packaged diff authorized for PR publishing.
type PublishFixture struct {
	RootDir   string
	Store     *state.FileStore
	ProjectID state.ProjectID
	TaskID    state.TaskID
	AttemptID state.AttemptID
	BaseSHA   string
	DiffSHA   string
	HeadSHA   string
	DiffPkg   publisher.DiffPackage
}

// SeedPublishApprovedTask creates a task with an execution attempt (in either completed or running state)
// and a valid human publish approval bound to exact DiffSHA and HeadSHA.
func SeedPublishApprovedTask(
	t *testing.T,
	clk *ManualClock,
	projectID state.ProjectID,
	taskID state.TaskID,
	completed bool,
) PublishFixture {
	t.Helper()

	rootDir := t.TempDir()
	store, err := state.NewFileStore(rootDir, state.WithClock(clk.Now), state.WithProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	SeedApprovedPlanTask(t, store, projectID, taskID)

	baseDir := t.TempDir()
	headDir := t.TempDir()
	WriteFile(t, filepath.Join(baseDir, "src", "calc.go"), "package src\n\nfunc Add(a, b int) int { return a - b }\n")
	WriteFile(t, filepath.Join(headDir, "src", "calc.go"), "package src\n\nfunc Add(a, b int) int { return a + b }\n")

	diffPkg, err := publisher.PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
	if err != nil {
		t.Fatalf("PackageWorkspaceDiff: %v", err)
	}

	attemptID := state.AttemptID("attempt-1")
	baseSHA := "1111111111111111111111111111111111111111"
	headSHA := "2222222222222222222222222222222222222222"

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
	if completed {
		if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionCompleted, "bounded loop completed", "worker-1"); err != nil {
			t.Fatalf("TransitionExecution(completed): %v", err)
		}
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

	return PublishFixture{
		RootDir:   rootDir,
		Store:     store,
		ProjectID: projectID,
		TaskID:    taskID,
		AttemptID: attemptID,
		BaseSHA:   baseSHA,
		DiffSHA:   diffPkg.DiffSHA,
		HeadSHA:   headSHA,
		DiffPkg:   diffPkg,
	}
}

// WriteFile writes content to fullPath creating parent directories as needed.
func WriteFile(t *testing.T, fullPath, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o750); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(fullPath), err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write %q: %v", fullPath, err)
	}
}

// RepoManifestPath resolves infra/lima/factory.yaml from the repository root.
func RepoManifestPath(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	manifest := filepath.Clean(filepath.Join(wd, "..", "..", "infra", "lima", "factory.yaml"))
	if _, err := os.Stat(manifest); err != nil {
		t.Fatalf("stat repo Lima manifest %q: %v", manifest, err)
	}
	return manifest
}

// OpenAIStopResponseJSON builds a valid OpenAI Chat Completions JSON response with finish_reason="stop".
func OpenAIStopResponseJSON(t *testing.T, id, content string, promptTokens, completionTokens int) []byte {
	t.Helper()
	payload := map[string]any{
		"id":    id,
		"model": TestModelName,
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
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal OpenAI stop response: %v", err)
	}
	return raw
}

// OpenAIToolCallResponseJSON builds an OpenAI Chat Completions JSON response with a single function tool call.
func OpenAIToolCallResponseJSON(t *testing.T, id, callID, toolName, rawArgs string, promptTokens, completionTokens int) []byte {
	t.Helper()
	payload := map[string]any{
		"id":    id,
		"model": TestModelName,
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
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal OpenAI tool call response: %v", err)
	}
	return raw
}

// AssertNoTempFilesRemaining fails if dir contains any leftover temp files matching prefixes.
func AssertNoTempFilesRemaining(t *testing.T, dir string, prefixes ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		for _, pfx := range prefixes {
			if len(name) >= len(pfx) && name[:len(pfx)] == pfx {
				t.Fatalf("leaked temp file %q in %q", name, dir)
			}
		}
	}
}
