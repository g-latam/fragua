package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/publisher"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
)

type cliPipeAddr string

func (a cliPipeAddr) Network() string { return "pipe" }
func (a cliPipeAddr) String() string  { return string(a) }

type cliPipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newCLIPipeListener() *cliPipeListener {
	return &cliPipeListener{
		conns: make(chan net.Conn),
		done:  make(chan struct{}),
	}
}

func (l *cliPipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *cliPipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *cliPipeListener) Addr() net.Addr {
	return cliPipeAddr("fragua.cli.offline.test")
}

func (l *cliPipeListener) DialContext(ctx context.Context) (net.Conn, error) {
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

// newOfflinePipeServer exercises real HTTP/1.1 framing over in-memory net.Pipe with zero host TCP sockets.
func newOfflinePipeServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	ln := newCLIPipeListener()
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

type fakeSandboxExecutor struct {
	mu    sync.Mutex
	calls []sandbox.CommandRequest
}

func (f *fakeSandboxExecutor) Run(_ context.Context, req sandbox.CommandRequest) (sandbox.CommandResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	return sandbox.CommandResult{Stdout: "ok\n", ExitCode: 0}, nil
}

func TestModelSmokeCommand(t *testing.T) {
	t.Run("mock provider JSON and ledger persistence", func(t *testing.T) {
		ledgerPath := filepath.Join(t.TempDir(), "smoke-ledger.json")
		app := newTestApp(nil, nil)

		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"model", "smoke",
			"--provider", "mock",
			"--ledger", ledgerPath,
			"--json",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("model smoke mock exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}

		var out struct {
			Provider            string             `json:"provider"`
			Model               string             `json:"model"`
			FinishReason        model.FinishReason `json:"finish_reason"`
			ToolCalls           []model.ToolCall   `json:"tool_calls"`
			Usage               model.Usage        `json:"usage"`
			CostUSD             model.CostUSD      `json:"cost_usd"`
			SecretGuardVerified bool               `json:"secret_guard_verified"`
			Ledger              struct {
				TotalCalls      int           `json:"total_calls"`
				SuccessfulCalls int           `json:"successful_calls"`
				HardCapUSD      model.CostUSD `json:"hard_cap_usd"`
				PersistedPath   string        `json:"persisted_path"`
			} `json:"ledger"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("decode model smoke json: %v (raw=%q)", err, stdout.String())
		}
		if out.Provider != "mock" || out.Model != "mock-phase0" {
			t.Errorf("unexpected provider/model: %+v", out)
		}
		if out.FinishReason != model.FinishToolCalls || len(out.ToolCalls) != 1 || out.ToolCalls[0].Name != "read_file" {
			t.Errorf("unexpected tool calls/finish reason: %+v", out)
		}
		if !out.SecretGuardVerified {
			t.Errorf("expected secret_guard_verified=true")
		}
		if out.Ledger.TotalCalls != 1 || out.Ledger.SuccessfulCalls != 1 || out.Ledger.PersistedPath != ledgerPath {
			t.Errorf("unexpected ledger status: %+v", out.Ledger)
		}

		loaded, err := telemetry.LoadJSON(ledgerPath)
		if err != nil {
			t.Fatalf("LoadJSON(%q) error: %v", ledgerPath, err)
		}
		rec, ok := loaded.GetTask("model-smoke")
		if !ok || rec.ModelCalls != 1 || rec.InputTokens <= 0 {
			t.Fatalf("unexpected persisted telemetry record: ok=%v rec=%+v", ok, rec)
		}
	})

	t.Run("mock provider text output", func(t *testing.T) {
		app := newTestApp(nil, nil)
		var stdout, stderr bytes.Buffer
		code := app.run([]string{"model", "smoke"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("model smoke text exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		text := stdout.String()
		if !strings.Contains(text, "provider=mock") || !strings.Contains(text, "model=mock-phase0") || !strings.Contains(text, "secret_guard=verified") {
			t.Errorf("unexpected text output: %q", text)
		}
	})

	t.Run("openai provider via offline net.Pipe and zero API key leakage", func(t *testing.T) {
		const secretKey = "sk-proj-offlineSmokeSecretKey1234567890"
		srv := newOfflinePipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				t.Errorf("path = %q, want /v1/chat/completions", r.URL.Path)
			}
			if r.Header.Get("Authorization") != "Bearer "+secretKey {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid key ` + secretKey + `"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": "chatcmpl-smoke-1",
				"model": "gpt-5-mini",
				"choices": [{
					"index": 0,
					"message": {
						"role": "assistant",
						"content": "",
						"tool_calls": [{
							"id": "call_1",
							"type": "function",
							"function": {
								"name": "read_file",
								"arguments": "{\"path\":\"README.md\"}"
							}
						}]
					},
					"finish_reason": "tool_calls"
				}],
				"usage": {"prompt_tokens": 50, "completion_tokens": 20}
			}`))
		}))

		app := newTestApp(map[string]string{"OPENAI_API_KEY": secretKey}, nil)
		app.httpClient = srv.Client()

		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"model", "smoke",
			"--provider", "openai",
			"--base-url", srv.URL + "/v1",
			"--max-usd", "0.05",
			"--json",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("model smoke openai exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if strings.Contains(stdout.String(), secretKey) || strings.Contains(stderr.String(), secretKey) {
			t.Fatalf("API key leaked in output!")
		}
		if !strings.Contains(stdout.String(), `"provider": "openai"`) || !strings.Contains(stdout.String(), `"model": "gpt-5-mini"`) {
			t.Errorf("unexpected openai smoke JSON: %s", stdout.String())
		}

		// Verify 401 auth failure never leaks API key.
		badApp := newTestApp(map[string]string{"OPENAI_API_KEY": "sk-proj-wrongKey98765432101234567890"}, nil)
		badApp.httpClient = srv.Client()
		stdout.Reset()
		stderr.Reset()
		code = badApp.run([]string{
			"model", "smoke",
			"--provider", "openai",
			"--base-url", srv.URL + "/v1",
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("openai 401 exit = %d, want 1", code)
		}
		if strings.Contains(stdout.String(), "sk-proj-wrongKey") || strings.Contains(stderr.String(), "sk-proj-wrongKey") {
			t.Fatalf("API key leaked on 401 failure!")
		}
		if !strings.Contains(stderr.String(), "authentication") {
			t.Errorf("expected auth error message, got %q", stderr.String())
		}
	})

	t.Run("error paths and validation", func(t *testing.T) {
		app := newTestApp(nil, nil)
		usageCases := [][]string{
			{"model"},
			{"model", "unknown"},
			{"model", "smoke", "--provider", "anthropic"},
			{"model", "smoke", "--max-usd", "1.50"},
			{"model", "smoke", "--max-usd", "0"},
			{"model", "smoke", "--input-price", "-1"},
			{"model", "smoke", "--output-price", "-1"},
			{"model", "smoke", "--api-key-env", "BAD ENV="},
		}
		for _, args := range usageCases {
			var stdout, stderr bytes.Buffer
			if code := app.run(args, &stdout, &stderr); code != 2 {
				t.Errorf("args %v: exit = %d, want 2 (stderr=%q)", args, code, stderr.String())
			}
		}

		// Help exits 0.
		var stdout, stderr bytes.Buffer
		if code := app.run([]string{"model", "help"}, &stdout, &stderr); code != 0 {
			t.Errorf("model help exit = %d, want 0", code)
		}

		// Missing OpenAI API key returns exit 1.
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{"model", "smoke", "--provider", "openai"}, &stdout, &stderr); code != 1 {
			t.Errorf("missing openai key exit = %d, want 1", code)
		}
	})
}

func TestRunCommand(t *testing.T) {
	setupApprovedTask := func(t *testing.T, app *cliApp, stateDir, project, taskID string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := app.run([]string{
			"task", "create",
			"--state-dir", stateDir,
			"--project", project,
			"--id", taskID,
			"--title", "Run test task",
		}, &stdout, &stderr); code != 0 {
			t.Fatalf("task create failed: %s", stderr.String())
		}
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{
			"plan", "record",
			"--state-dir", stateDir,
			"--project", project,
			"--task", taskID,
			"--summary", "Implement bounded fix",
			"--json",
		}, &stdout, &stderr); code != 0 {
			t.Fatalf("plan record failed: %s", stderr.String())
		}
		var planOut struct {
			PlanVersion int    `json:"plan_version"`
			PlanHash    string `json:"plan_hash"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &planOut); err != nil {
			t.Fatalf("decode plan record: %v", err)
		}
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{
			"approve", "plan",
			"--state-dir", stateDir,
			"--project", project,
			"--task", taskID,
			"--version", "1",
			"--hash", planOut.PlanHash,
			"--by", "alice",
		}, &stdout, &stderr); code != 0 {
			t.Fatalf("approve plan failed: %s", stderr.String())
		}
	}

	t.Run("approved mock run succeeds and persists telemetry ledger", func(t *testing.T) {
		stateDir := t.TempDir()
		workspace := t.TempDir()
		if err := os.WriteFile(filepath.Join(workspace, "README.md"), []byte("# Fragua\n"), 0o600); err != nil {
			t.Fatalf("write README: %v", err)
		}
		ledgerPath := filepath.Join(t.TempDir(), "run-ledger.json")
		app := newTestApp(nil, nil)
		setupApprovedTask(t, app, stateDir, "proj-run", "task-1")

		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"run",
			"--state-dir", stateDir,
			"--project", "proj-run",
			"--task", "task-1",
			"--workspace", workspace,
			"--prompt", "Inspect workspace and summarize",
			"--provider", "mock",
			"--sandbox", "mock",
			"--ledger", ledgerPath,
			"--json",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("fragua run exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}

		var out struct {
			ProjectID         state.ProjectID       `json:"project_id"`
			TaskID            state.TaskID          `json:"task_id"`
			AttemptID         state.AttemptID       `json:"attempt_id"`
			ExecutionStatus   state.ExecutionStatus `json:"execution_status"`
			Steps             int                   `json:"steps"`
			ToolCallsExecuted int                   `json:"tool_calls_executed"`
			TotalTokens       int                   `json:"total_tokens"`
			LedgerPath        string                `json:"ledger_path"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("decode run json: %v (raw=%q)", err, stdout.String())
		}
		if out.ExecutionStatus != state.ExecutionCompleted || out.Steps != 2 || out.ToolCallsExecuted != 1 || out.TotalTokens <= 0 {
			t.Fatalf("unexpected run output: %+v", out)
		}

		// Verify persisted ledger works with fragua report.
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{"report", "--ledger", ledgerPath, "--format", "json"}, &stdout, &stderr); code != 0 {
			t.Fatalf("report on run ledger exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
	})

	t.Run("rejects unapproved task and stopped task via StopGuard", func(t *testing.T) {
		stateDir := t.TempDir()
		workspace := t.TempDir()
		app := newTestApp(nil, nil)

		var stdout, stderr bytes.Buffer
		if code := app.run([]string{
			"task", "create",
			"--state-dir", stateDir,
			"--project", "proj-guard",
			"--id", "task-unapproved",
			"--title", "Unapproved",
		}, &stdout, &stderr); code != 0 {
			t.Fatalf("create task failed: %s", stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		code := app.run([]string{
			"run",
			"--state-dir", stateDir,
			"--project", "proj-guard",
			"--task", "task-unapproved",
			"--workspace", workspace,
			"--prompt", "Try running without approval",
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("unapproved run exit = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "plan approval") {
			t.Errorf("expected plan approval error, got %q", stderr.String())
		}

		// Create approved task, stop it with fragua stop, then confirm fragua run fails closed.
		setupApprovedTask(t, app, stateDir, "proj-guard", "task-stopped")
		stdout.Reset()
		stderr.Reset()
		if code := app.run([]string{
			"stop",
			"--state-dir", stateDir,
			"--project", "proj-guard",
			"--task", "task-stopped",
			"--by", "alice",
			"--reason", "operator halt",
		}, &stdout, &stderr); code != 0 {
			t.Fatalf("stop task failed: %s", stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = app.run([]string{
			"run",
			"--state-dir", stateDir,
			"--project", "proj-guard",
			"--task", "task-stopped",
			"--workspace", workspace,
			"--prompt", "Must not run after stop",
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("stopped run exit = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "stopped") {
			t.Errorf("expected stopped error, got %q", stderr.String())
		}
	})

	t.Run("lima sandbox offline wiring via injectable executor", func(t *testing.T) {
		stateDir := t.TempDir()
		workspace := t.TempDir()
		if err := os.WriteFile(filepath.Join(workspace, "app.ts"), []byte("export const x = 1;\n"), 0o600); err != nil {
			t.Fatalf("write file: %v", err)
		}
		limaHome := filepath.Join(t.TempDir(), "isolated-lima")
		manifest := filepath.Join("..", "..", "infra", "lima", "factory.yaml")
		factoryctl := filepath.Join(t.TempDir(), "factoryctl")
		if err := os.WriteFile(factoryctl, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write factoryctl: %v", err)
		}

		execStub := &fakeSandboxExecutor{}
		app := newTestApp(nil, nil)
		app.sandboxExecutor = execStub
		setupApprovedTask(t, app, stateDir, "proj-lima", "task-lima")

		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"run",
			"--state-dir", stateDir,
			"--project", "proj-lima",
			"--task", "task-lima",
			"--workspace", workspace,
			"--prompt", "Run with offline lima runner",
			"--sandbox", "lima",
			"--lima-home", limaHome,
			"--manifest", manifest,
			"--factoryctl", factoryctl,
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("run with lima sandbox exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if len(execStub.calls) < 2 {
			t.Errorf("expected factoryctl validate + reset-ephemeral calls, got %d", len(execStub.calls))
		}
	})

	t.Run("run with openai provider over net.Pipe and max-steps budget enforcement", func(t *testing.T) {
		const secretKey = "sk-proj-runOpenAISecret1234567890abcdef"
		srv := newOfflinePipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+secretKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": "chatcmpl-run-1",
				"model": "gpt-5-mini",
				"choices": [{
					"index": 0,
					"message": {"role": "assistant", "content": "Done safely offline."},
					"finish_reason": "stop"
				}],
				"usage": {"prompt_tokens": 30, "completion_tokens": 12}
			}`))
		}))

		stateDir := t.TempDir()
		workspace := t.TempDir()
		app := newTestApp(map[string]string{"OPENAI_API_KEY": secretKey}, nil)
		app.httpClient = srv.Client()
		setupApprovedTask(t, app, stateDir, "proj-oai", "task-oai")

		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"run",
			"--state-dir", stateDir,
			"--project", "proj-oai",
			"--task", "task-oai",
			"--workspace", workspace,
			"--prompt", "Complete safely",
			"--provider", "openai",
			"--base-url", srv.URL + "/v1",
			"--max-usd", "0.50",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("openai run exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if strings.Contains(stdout.String(), secretKey) || strings.Contains(stderr.String(), secretKey) {
			t.Fatalf("fragua run leaked OpenAI API key!")
		}
		if !strings.Contains(stdout.String(), "Done safely offline.") {
			t.Errorf("unexpected run stdout: %q", stdout.String())
		}

		// Verify --max-steps 1 fails closed on 2-step mock provider and persists failed telemetry.
		ledgerPath := filepath.Join(t.TempDir(), "failed-run-ledger.json")
		setupApprovedTask(t, app, stateDir, "proj-oai", "task-steps")
		stdout.Reset()
		stderr.Reset()
		code = app.run([]string{
			"run",
			"--state-dir", stateDir,
			"--project", "proj-oai",
			"--task", "task-steps",
			"--workspace", workspace,
			"--prompt", "Hit step limit",
			"--provider", "mock",
			"--max-steps", "1",
			"--ledger", ledgerPath,
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("max-steps=1 exit = %d, want 1", code)
		}
		if _, err := telemetry.LoadJSON(ledgerPath); err != nil {
			t.Fatalf("expected failed run telemetry ledger to be persisted: %v", err)
		}
	})

	t.Run("run flag validation errors", func(t *testing.T) {
		app := newTestApp(nil, nil)
		cases := [][]string{
			{"run"},
			{"run", "--state-dir", "/tmp", "--project", "p", "--task", "t", "--workspace", "/tmp", "--prompt", "hi", "--provider", "bad"},
			{"run", "--state-dir", "/tmp", "--project", "p", "--task", "t", "--workspace", "/tmp", "--prompt", "hi", "--sandbox", "docker"},
			{"run", "--state-dir", "/tmp", "--project", "p", "--task", "t", "--workspace", "/tmp", "--prompt", "hi", "--max-steps", "0"},
			{"run", "--state-dir", "/tmp", "--project", "p", "--task", "t", "--workspace", "/tmp", "--prompt", "hi", "--max-usd", "0"},
			{"run", "--state-dir", "/tmp", "--project", "p", "--task", "t", "--workspace", "/tmp", "--prompt", "hi", "--max-usd", "500"},
		}
		for _, args := range cases {
			var stdout, stderr bytes.Buffer
			if code := app.run(args, &stdout, &stderr); code != 2 {
				t.Errorf("args %v: exit = %d, want 2 (stderr=%q)", args, code, stderr.String())
			}
		}
	})
}

func TestDiffCommand(t *testing.T) {
	baseDir := t.TempDir()
	headDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(baseDir, "keep.txt"), []byte("same\n"), 0o600); err != nil {
		t.Fatalf("write base keep: %v", err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "edit.txt"), []byte("old line\n"), 0o600); err != nil {
		t.Fatalf("write base edit: %v", err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "remove.txt"), []byte("bye\n"), 0o600); err != nil {
		t.Fatalf("write base remove: %v", err)
	}

	if err := os.WriteFile(filepath.Join(headDir, "keep.txt"), []byte("same\n"), 0o600); err != nil {
		t.Fatalf("write head keep: %v", err)
	}
	if err := os.WriteFile(filepath.Join(headDir, "edit.txt"), []byte("new line\n"), 0o600); err != nil {
		t.Fatalf("write head edit: %v", err)
	}
	if err := os.WriteFile(filepath.Join(headDir, "add.txt"), []byte("added content\n"), 0o600); err != nil {
		t.Fatalf("write head add: %v", err)
	}

	app := newTestApp(nil, nil)

	var stdout1, stderr1 bytes.Buffer
	code := app.run([]string{"diff", "--base-dir", baseDir, "--head-dir", headDir, "--json"}, &stdout1, &stderr1)
	if code != 0 {
		t.Fatalf("fragua diff json exit = %d, want 0 (stderr=%q)", code, stderr1.String())
	}
	var out1 struct {
		DiffSHA    string         `json:"diff_sha"`
		Added      []string       `json:"added"`
		Modified   []string       `json:"modified"`
		Deleted    []string       `json:"deleted"`
		TotalBytes int64          `json:"total_bytes"`
		Artifact   state.Artifact `json:"artifact"`
	}
	if err := json.Unmarshal(stdout1.Bytes(), &out1); err != nil {
		t.Fatalf("decode diff json: %v", err)
	}
	if len(out1.DiffSHA) != 64 || !out1.Artifact.Redacted {
		t.Fatalf("unexpected diff output: %+v", out1)
	}
	if len(out1.Added) != 1 || out1.Added[0] != "add.txt" || len(out1.Modified) != 1 || len(out1.Deleted) != 1 {
		t.Fatalf("unexpected file lists: %+v", out1)
	}

	// Deterministic repeatability and text mode.
	var stdout2, stderr2 bytes.Buffer
	code = app.run([]string{"diff", "--base-dir", baseDir, "--head-dir", headDir}, &stdout2, &stderr2)
	if code != 0 {
		t.Fatalf("fragua diff text exit = %d, want 0 (stderr=%q)", code, stderr2.String())
	}
	if !strings.Contains(stdout2.String(), out1.DiffSHA) || !strings.Contains(stdout2.String(), "add.txt") {
		t.Errorf("unexpected diff text output: %q", stdout2.String())
	}

	// Secret in head workspace must fail closed WITHOUT leaking secret value.
	const leakedMarker = "ghp_secretDiffLeakMarker1234567890abcdef"
	secretHead := t.TempDir()
	if err := os.WriteFile(filepath.Join(secretHead, "leak.txt"), []byte("token="+leakedMarker+"\n"), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}
	stdout2.Reset()
	stderr2.Reset()
	code = app.run([]string{"diff", "--base-dir", baseDir, "--head-dir", secretHead}, &stdout2, &stderr2)
	if code != 1 {
		t.Fatalf("secret diff exit = %d, want 1", code)
	}
	if strings.Contains(stdout2.String(), leakedMarker) || strings.Contains(stderr2.String(), leakedMarker) {
		t.Fatalf("fragua diff leaked secret value!")
	}

	// Missing required flags -> exit 2.
	stdout2.Reset()
	stderr2.Reset()
	if code := app.run([]string{"diff", "--base-dir", baseDir}, &stdout2, &stderr2); code != 2 {
		t.Errorf("missing head-dir exit = %d, want 2", code)
	}
}

func TestPublishCommandSafetyAndDryRun(t *testing.T) {
	const (
		diffSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		headSHA = "0123456789abcdef0123456789abcdef01234567"
	)

	setupPublishTask := func(t *testing.T, approvePublish bool) (string, *cliApp) {
		t.Helper()
		stateDir := t.TempDir()
		app := newTestApp(nil, nil)
		store, err := state.NewFileStore(stateDir, state.WithClock(app.now))
		if err != nil {
			t.Fatalf("new store: %v", err)
		}
		if _, err := store.CreateTask(state.Task{ID: "task-pub", ProjectID: "proj-pub", Title: "Publish me"}, "op"); err != nil {
			t.Fatalf("create task: %v", err)
		}
		planHash := state.ComputeSHA256([]byte("plan"))
		if _, err := store.RecordPlan("proj-pub", "task-pub", state.PlanRevision{Summary: "plan", ContentHash: planHash}, "op"); err != nil {
			t.Fatalf("record plan: %v", err)
		}
		if _, err := store.RecordApproval("proj-pub", "task-pub", state.Approval{
			ID:          "app-plan-1",
			Scope:       state.ApprovalScopePlan,
			Approver:    "alice",
			ActorType:   state.ActorHuman,
			PlanVersion: 1,
			PlanHash:    planHash,
			Decision:    state.DecisionApproved,
		}); err != nil {
			t.Fatalf("approve plan: %v", err)
		}
		if _, err := store.TransitionExecution("proj-pub", "task-pub", state.ExecutionPlanning, "planning", "op"); err != nil {
			t.Fatalf("transition planning: %v", err)
		}
		if _, err := store.TransitionExecution("proj-pub", "task-pub", state.ExecutionAwaitingPlanApproval, "awaiting approval", "op"); err != nil {
			t.Fatalf("transition awaiting approval: %v", err)
		}
		if _, err := store.StartAttempt("proj-pub", "task-pub", state.StartAttemptInput{
			AttemptID: "attempt-1",
			Actor:     "worker",
			DiffSHA:   diffSHA,
			HeadSHA:   headSHA,
		}); err != nil {
			t.Fatalf("start attempt: %v", err)
		}
		if _, err := store.TransitionExecution("proj-pub", "task-pub", state.ExecutionCompleted, "done", "worker"); err != nil {
			t.Fatalf("complete attempt: %v", err)
		}
		if approvePublish {
			if _, err := store.RecordApproval("proj-pub", "task-pub", state.Approval{
				ID:           "app-pub-1",
				Scope:        state.ApprovalScopePublish,
				Approver:     "alice",
				ActorType:    state.ActorHuman,
				TargetSHA:    headSHA,
				BoundDiffSHA: diffSHA,
				BoundHeadSHA: headSHA,
				Decision:     state.DecisionApproved,
			}); err != nil {
				t.Fatalf("approve publish: %v", err)
			}
		}
		return stateDir, app
	}

	t.Run("rejects protected branches before git or github", func(t *testing.T) {
		stateDir, app := setupPublishTask(t, true)
		for _, branch := range []string{"main", "master", "release/v1", "refs/heads/main"} {
			var stdout, stderr bytes.Buffer
			code := app.run([]string{
				"publish",
				"--state-dir", stateDir,
				"--project", "proj-pub",
				"--task", "task-pub",
				"--repo", "g-latam/fragua",
				"--head", branch,
				"--title", "Bad push",
				"--diff-sha", diffSHA,
				"--head-sha", headSHA,
				"--dry-run",
			}, &stdout, &stderr)
			if code != 1 {
				t.Errorf("protected branch %q exit = %d, want 1", branch, code)
			}
			if !strings.Contains(stderr.String(), "protected branch") {
				t.Errorf("protected branch %q stderr = %q, want protected branch message", branch, stderr.String())
			}
		}
	})

	t.Run("rejects missing publish approval", func(t *testing.T) {
		stateDir, app := setupPublishTask(t, false)
		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"publish",
			"--state-dir", stateDir,
			"--project", "proj-pub",
			"--task", "task-pub",
			"--repo", "g-latam/fragua",
			"--head", "feat/no-approval",
			"--title", "Unapproved PR",
			"--diff-sha", diffSHA,
			"--head-sha", headSHA,
			"--dry-run",
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("missing approval exit = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "publish approval") {
			t.Errorf("stderr = %q, want publish approval error", stderr.String())
		}
	})

	t.Run("rejects secret in diff-file without leaking value", func(t *testing.T) {
		stateDir, app := setupPublishTask(t, true)
		const secretMarker = "sk-proj-secretDiffFileToken1234567890"
		diffFile := filepath.Join(t.TempDir(), "change.patch")
		if err := os.WriteFile(diffFile, []byte("+OPENAI_API_KEY="+secretMarker+"\n"), 0o600); err != nil {
			t.Fatalf("write diff file: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"publish",
			"--state-dir", stateDir,
			"--project", "proj-pub",
			"--task", "task-pub",
			"--repo", "g-latam/fragua",
			"--head", "feat/secret-diff",
			"--title", "Clean title",
			"--diff-sha", diffSHA,
			"--head-sha", headSHA,
			"--diff-file", diffFile,
			"--dry-run",
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("secret diff-file exit = %d, want 1", code)
		}
		if strings.Contains(stdout.String(), secretMarker) || strings.Contains(stderr.String(), secretMarker) {
			t.Fatalf("publish leaked secret from --diff-file!")
		}
	})

	t.Run("dry-run succeeds without GITHUB_TOKEN and supports --collect-ci", func(t *testing.T) {
		stateDir, app := setupPublishTask(t, true)
		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"publish",
			"--state-dir", stateDir,
			"--project", "proj-pub",
			"--task", "task-pub",
			"--repo", "g-latam/fragua",
			"--head", "feat/dry-run-pr",
			"--title", "Dry run PR",
			"--body", "Redacted summary",
			"--diff-sha", diffSHA,
			"--head-sha", headSHA,
			"--dry-run",
			"--collect-ci",
			"--json",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("dry-run publish exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		var out struct {
			DryRun     bool                  `json:"dry_run"`
			PR         publisher.PullRequestRef `json:"pr"`
			CIEvidence *publisher.CIEvidence `json:"ci_evidence"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("decode dry-run json: %v", err)
		}
		if !out.DryRun || out.PR.State != "dry-run" || out.CIEvidence == nil || out.CIEvidence.CIStatus != state.CIPending {
			t.Fatalf("unexpected dry-run output: %+v", out)
		}

		// Also verify text output mode on dry-run with --collect-ci and missing/invalid flags.
		stateDirText, appText := setupPublishTask(t, true)
		stdout.Reset()
		stderr.Reset()
		code = appText.run([]string{
			"publish",
			"--state-dir", stateDirText,
			"--project", "proj-pub",
			"--task", "task-pub",
			"--repo", "g-latam/fragua",
			"--head", "feat/dry-run-text",
			"--title", "Dry run text PR",
			"--diff-sha", diffSHA,
			"--head-sha", headSHA,
			"--dry-run",
			"--collect-ci",
		}, &stdout, &stderr)
		if code != 0 || !strings.Contains(stdout.String(), "dry_run=true") || !strings.Contains(stdout.String(), "ci evidence:") {
			t.Fatalf("dry-run text output failed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}

		for _, badArgs := range [][]string{
			{"publish"},
			{"publish", "--state-dir", stateDirText, "--project", "p", "--task", "t", "--repo", "o/r", "--head", "feat/x", "--title", "t", "--diff-sha", diffSHA, "--head-sha", headSHA, "--token-env", "BAD ENV="},
		} {
			stdout.Reset()
			stderr.Reset()
			if code := appText.run(badArgs, &stdout, &stderr); code != 2 {
				t.Errorf("args %v: exit = %d, want 2 (stderr=%q)", badArgs, code, stderr.String())
			}
		}
	})

	t.Run("missing GITHUB_TOKEN and HTTP 401 never leak token", func(t *testing.T) {
		stateDir, app := setupPublishTask(t, true)
		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"publish",
			"--state-dir", stateDir,
			"--project", "proj-pub",
			"--task", "task-pub",
			"--repo", "g-latam/fragua",
			"--repo-dir", t.TempDir(),
			"--head", "feat/no-token",
			"--title", "No token PR",
			"--diff-sha", diffSHA,
			"--head-sha", headSHA,
		}, &stdout, &stderr)
		if code != 1 || !strings.Contains(stderr.String(), "GITHUB_TOKEN") {
			t.Fatalf("missing token: code=%d stderr=%q", code, stderr.String())
		}

		// HTTP 401 with real net.Pipe server must never leak token.
		const secretGH = "ghp_publishAuthSecret9876543210abcdef"
		srv := newOfflinePipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"bad credentials ` + secretGH + `"}`))
		}))
		appWithToken := newTestApp(map[string]string{"GITHUB_TOKEN": secretGH}, nil)
		appWithToken.httpClient = srv.Client()
		appWithToken.gitCommandRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return []byte("pushed\n"), nil
		}

		stdout.Reset()
		stderr.Reset()
		code = appWithToken.run([]string{
			"publish",
			"--state-dir", stateDir,
			"--project", "proj-pub",
			"--task", "task-pub",
			"--repo", "g-latam/fragua",
			"--repo-dir", t.TempDir(),
			"--head", "feat/auth-fail",
			"--title", "Auth fail PR",
			"--diff-sha", diffSHA,
			"--head-sha", headSHA,
			"--api-base", srv.URL,
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("github 401 exit = %d, want 1", code)
		}
		if strings.Contains(stdout.String(), secretGH) || strings.Contains(stderr.String(), secretGH) {
			t.Fatalf("publish leaked GITHUB_TOKEN on 401 error!")
		}
	})
}

func TestFullOfflineOperatorWorkflow(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not found in PATH")
	}

	const ghToken = "ghp_offlineWorkflowToken1234567890abcdef"
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	ledgerPath := filepath.Join(tmp, "telemetry.json")
	baseDir := filepath.Join(tmp, "base")
	headDir := filepath.Join(tmp, "head")
	bareDir := filepath.Join(tmp, "remote.git")

	for _, d := range []string{baseDir, headDir, bareDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(baseDir, "main.go"), []byte("package demo\n\nfunc Value() int { return 1 }\n"), 0o600); err != nil {
		t.Fatalf("write base main.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(headDir, "main.go"), []byte("package demo\n\nfunc Value() int { return 2 }\n"), 0o600); err != nil {
		t.Fatalf("write head main.go: %v", err)
	}

	// Set up a real local git repository + bare remote in TempDir to exercise real OSGitPusher end-to-end.
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Fragua E2E",
			"GIT_AUTHOR_EMAIL=e2e@fragua.local",
			"GIT_COMMITTER_NAME=Fragua E2E",
			"GIT_COMMITTER_EMAIL=e2e@fragua.local",
			"GIT_TERMINAL_PROMPT=0",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(bareDir, "init", "--bare")
	runGit(headDir, "init")
	runGit(headDir, "checkout", "-b", "feat/e2e-fix")
	runGit(headDir, "remote", "add", "origin", bareDir)
	runGit(headDir, "add", "main.go")
	runGit(headDir, "commit", "-m", "feat: update value to 2")
	headSHA := runGit(headDir, "rev-parse", "HEAD")

	// Start an offline net.Pipe GitHub API server (ZERO host TCP sockets).
	srv := newOfflinePipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+ghToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/g-latam/fragua/pulls":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{
				"number": 77,
				"html_url": "https://github.com/g-latam/fragua/pull/77",
				"state": "open",
				"draft": false,
				"head": {"ref": "feat/e2e-fix", "sha": "` + headSHA + `"},
				"base": {"ref": "main"}
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/g-latam/fragua/commits/"+headSHA+"/check-runs":
			if r.URL.Query().Get("per_page") != "100" {
				t.Errorf("expected per_page=100, got %q", r.URL.Query().Get("per_page"))
			}
			_, _ = w.Write([]byte(`{
				"total_count": 2,
				"check_runs": [
					{"id": 1, "name": "go-test", "status": "completed", "conclusion": "success", "html_url": "https://github.com/g-latam/fragua/runs/1", "head_sha": "` + headSHA + `"},
					{"id": 2, "name": "go-vet", "status": "completed", "conclusion": "success", "html_url": "https://github.com/g-latam/fragua/runs/2", "head_sha": "` + headSHA + `"}
				]
			}`))
		default:
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	app := newTestApp(map[string]string{"GITHUB_TOKEN": ghToken}, nil)
	app.httpClient = srv.Client()

	runStep := func(name string, args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := app.run(args, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("step %s failed: exit=%d stderr=%q stdout=%q", name, code, stderr.String(), stdout.String())
		}
		if strings.Contains(stdout.String(), ghToken) || strings.Contains(stderr.String(), ghToken) {
			t.Fatalf("step %s leaked GITHUB_TOKEN!", name)
		}
		return stdout.String()
	}

	// 1. task create
	runStep("task create",
		"task", "create",
		"--state-dir", stateDir,
		"--project", "proj-e2e",
		"--id", "task-e2e",
		"--title", "Full offline workflow",
	)

	// 2. plan record
	planJSON := runStep("plan record",
		"plan", "record",
		"--state-dir", stateDir,
		"--project", "proj-e2e",
		"--task", "task-e2e",
		"--summary", "Update demo.Value to 2",
		"--files", "main.go",
		"--json",
	)
	var planOut struct {
		PlanVersion int    `json:"plan_version"`
		PlanHash    string `json:"plan_hash"`
	}
	if err := json.Unmarshal([]byte(planJSON), &planOut); err != nil {
		t.Fatalf("decode plan: %v", err)
	}

	// 3. approve plan
	runStep("approve plan",
		"approve", "plan",
		"--state-dir", stateDir,
		"--project", "proj-e2e",
		"--task", "task-e2e",
		"--version", "1",
		"--hash", planOut.PlanHash,
		"--by", "alice",
	)

	// 4. run
	runStep("run",
		"run",
		"--state-dir", stateDir,
		"--project", "proj-e2e",
		"--task", "task-e2e",
		"--workspace", headDir,
		"--prompt", "Verify main.go change",
		"--provider", "mock",
		"--sandbox", "mock",
		"--ledger", ledgerPath,
	)

	// 5. diff (use clean head snapshot without .git so transfer rules allow every file)
	cleanHead := filepath.Join(tmp, "clean-head")
	if err := os.MkdirAll(cleanHead, 0o750); err != nil {
		t.Fatalf("mkdir cleanHead: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cleanHead, "main.go"), []byte("package demo\n\nfunc Value() int { return 2 }\n"), 0o600); err != nil {
		t.Fatalf("write cleanHead main.go: %v", err)
	}
	diffJSON := runStep("diff",
		"diff",
		"--base-dir", baseDir,
		"--head-dir", cleanHead,
		"--json",
	)
	var diffOut struct {
		DiffSHA string `json:"diff_sha"`
	}
	if err := json.Unmarshal([]byte(diffJSON), &diffOut); err != nil {
		t.Fatalf("decode diff: %v", err)
	}

	// Bind diff_sha + head_sha on durable task before human publish approval.
	store, err := state.NewFileStore(stateDir, state.WithClock(app.now))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, err := store.UpdateTaskSHAs("proj-e2e", "task-e2e", "", diffOut.DiffSHA, headSHA, "operator"); err != nil {
		t.Fatalf("UpdateTaskSHAs: %v", err)
	}

	// 6. approve publish
	runStep("approve publish",
		"approve", "publish",
		"--state-dir", stateDir,
		"--project", "proj-e2e",
		"--task", "task-e2e",
		"--diff-sha", diffOut.DiffSHA,
		"--head-sha", headSHA,
		"--by", "alice",
	)

	// 7. publish --collect-ci (real OSGitPusher -> bare remote, real HTTPGitHubClient -> net.Pipe server)
	pubJSON := runStep("publish --collect-ci",
		"publish",
		"--state-dir", stateDir,
		"--project", "proj-e2e",
		"--task", "task-e2e",
		"--repo", "g-latam/fragua",
		"--repo-dir", headDir,
		"--remote", "origin",
		"--base", "main",
		"--head", "feat/e2e-fix",
		"--title", "feat: update demo value to 2",
		"--body", "Verified offline E2E workflow",
		"--diff-sha", diffOut.DiffSHA,
		"--head-sha", headSHA,
		"--api-base", srv.URL,
		"--collect-ci",
		"--json",
	)
	var pubOut struct {
		PR         publisher.PullRequestRef `json:"pr"`
		CIStatus   state.CIStatus           `json:"ci_status"`
		CIEvidence *publisher.CIEvidence    `json:"ci_evidence"`
	}
	if err := json.Unmarshal([]byte(pubJSON), &pubOut); err != nil {
		t.Fatalf("decode publish output: %v", err)
	}
	if pubOut.PR.Number != 77 || pubOut.CIEvidence == nil || pubOut.CIEvidence.CIStatus != state.CIPassed {
		t.Fatalf("unexpected publish output: %+v", pubOut)
	}

	// Verify bare remote received exact commit SHA.
	pushedSHA := runGit(bareDir, "rev-parse", "refs/heads/feat/e2e-fix")
	if pushedSHA != headSHA {
		t.Fatalf("remote ref SHA = %q, want %q", pushedSHA, headSHA)
	}

	// Verify durable task state: ci=passed, execution=completed, acceptance MUST remain pending!
	showText := runStep("task show",
		"task", "show",
		"--state-dir", stateDir,
		"--project", "proj-e2e",
		"--id", "task-e2e",
	)
	if !strings.Contains(showText, "execution=completed ci=passed acceptance=pending") {
		t.Fatalf("unexpected task status after publish --collect-ci: %q", showText)
	}

	// Verify publish text output mode too (dry-run on second call or check text output separately).
	_ = time.Second
}
