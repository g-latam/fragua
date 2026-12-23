package api

import (
	"context"
	"encoding/json"
	"errors"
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

	"github.com/g-latam/fragua/internal/benchmark"
	"github.com/g-latam/fragua/internal/control"
	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/publisher"
	"github.com/g-latam/fragua/internal/recovery"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
	"github.com/g-latam/fragua/internal/worker"
)

// newOfflinePipeHTTPServer creates an in-memory HTTP server backed strictly by net.Pipe
// so OpenAI and GitHub adapter tests exercise full HTTP/1.1 framing with zero host TCP sockets.
func newOfflinePipeHTTPServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	ln := newPipeListener()
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener = ln
	srv.Start()
	srv.Client().Transport = &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	t.Cleanup(srv.Close)
	return srv
}

type stubBenchmarkVerifier struct {
	calls atomic.Int32
}

func (v *stubBenchmarkVerifier) Verify(_ context.Context, _ string) (benchmark.VerifyResult, error) {
	v.calls.Add(1)
	return benchmark.VerifyResult{
		TestsPassed: true,
		LintPassed:  true,
		Duration:    2 * time.Millisecond,
		Summary:     "tests=pass (exit=0) lint=pass (exit=0)",
		ExitCode:    0,
	}, nil
}

func newWorkbenchTestServer(t *testing.T, mutate func(*ServerConfig)) (*Server, *state.FileStore, string) {
	t.Helper()
	stateDir := t.TempDir()
	fixed := time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)
	clock := func() time.Time { return fixed }

	store, err := state.NewFileStore(stateDir, state.WithClock(clock))
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}
	checkpoints, err := recovery.NewCheckpointStore(stateDir, recovery.WithCheckpointClock(clock))
	if err != nil {
		t.Fatalf("NewCheckpointStore failed: %v", err)
	}
	reconciler, err := recovery.NewReconciler(store, checkpoints, nil, &stubProcessInspector{alive: map[int]bool{}}, clock)
	if err != nil {
		t.Fatalf("NewReconciler failed: %v", err)
	}
	stopCtrl, err := control.NewStopController(control.StopControllerConfig{
		Store:    store,
		LatchDir: stateDir,
		Clock:    clock,
	})
	if err != nil {
		t.Fatalf("NewStopController failed: %v", err)
	}

	cfg := ServerConfig{
		Addr:              "127.0.0.1:8787",
		Auth:              AuthConfig{BearerToken: testBearerToken},
		Store:             store,
		Telemetry:         telemetry.NewCollector(),
		StateDir:          stateDir,
		ManifestPath:      filepath.Join("..", "..", "infra", "lima", "factory.yaml"),
		FactoryCtlPath:    filepath.Join("..", "..", "infra", "lima", "factoryctl"),
		Reconciler:        reconciler,
		StopController:    stopCtrl,
		Clock:             clock,
		Getenv:            func(string) string { return "" },
		DefaultTasksDir:   filepath.Join("..", "..", "benchmark", "tasks"),
		DefaultRepoDir:    filepath.Join("..", "..", "benchmark", "repo-a"),
		BenchmarkVerifier: &stubBenchmarkVerifier{},
	}
	if mutate != nil {
		mutate(&cfg)
	}

	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	return srv, store, stateDir
}

func seedApprovedTaskForRun(t *testing.T, store *state.FileStore, projectID state.ProjectID, taskID state.TaskID) {
	t.Helper()
	if _, err := store.CreateTask(state.Task{
		ID:          taskID,
		ProjectID:   projectID,
		Title:       "Implement workbench parity",
		Description: "Bounded offline run",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	h1 := state.ComputeSHA256([]byte("plan-v1"))
	if _, err := store.RecordPlan(projectID, taskID, state.PlanRevision{
		Summary:     "Implement parity endpoint",
		ContentHash: h1,
	}, "seto"); err != nil {
		t.Fatalf("RecordPlan: %v", err)
	}
	if _, err := store.RecordApproval(projectID, taskID, state.Approval{
		ID:          "app-plan-1",
		Scope:       state.ApprovalScopePlan,
		Approver:    "seto",
		ActorType:   state.ActorHuman,
		PlanVersion: 1,
		PlanHash:    h1,
		Decision:    state.DecisionApproved,
		Reason:      "Approved for bounded run",
	}); err != nil {
		t.Fatalf("RecordApproval(plan): %v", err)
	}
}

func seedApprovedTaskForPublish(
	t *testing.T,
	store *state.FileStore,
	projectID state.ProjectID,
	taskID state.TaskID,
	diffSHA string,
	headSHA string,
) {
	t.Helper()
	seedApprovedTaskForRun(t, store, projectID, taskID)
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionPlanning, "plan", "worker"); err != nil {
		t.Fatalf("TransitionExecution(planning): %v", err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionAwaitingPlanApproval, "await", "worker"); err != nil {
		t.Fatalf("TransitionExecution(awaiting): %v", err)
	}
	if _, err := store.StartAttempt(projectID, taskID, state.StartAttemptInput{
		AttemptID: "attempt-1",
		Actor:     "worker",
		BaseSHA:   "0123456789abcdef0123456789abcdef01234567",
		DiffSHA:   diffSHA,
		HeadSHA:   headSHA,
	}); err != nil {
		t.Fatalf("StartAttempt: %v", err)
	}
	if _, err := store.TransitionExecution(projectID, taskID, state.ExecutionCompleted, "done", "worker"); err != nil {
		t.Fatalf("TransitionExecution(completed): %v", err)
	}
	if _, err := store.RecordApproval(projectID, taskID, state.Approval{
		ID:           "app-pub-1",
		Scope:        state.ApprovalScopePublish,
		Approver:     "seto",
		ActorType:    state.ActorHuman,
		TargetSHA:    headSHA,
		BoundDiffSHA: diffSHA,
		BoundHeadSHA: headSHA,
		Decision:     state.DecisionApproved,
		Reason:       "Exact diff and head verified",
	}); err != nil {
		t.Fatalf("RecordApproval(publish): %v", err)
	}
}

func TestWorkbenchEndpoints_SecurityDefenses(t *testing.T) {
	srv, store, _ := newWorkbenchTestServer(t, nil)
	if _, err := store.CreateTask(state.Task{
		ID:        "t1",
		ProjectID: "fragua",
		Title:     "Security parity task",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	h := srv.Handler()

	paths := []string{
		"/api/v1/model/smoke",
		"/api/v1/diff",
		"/api/v1/projects/fragua/tasks/t1/run",
		"/api/v1/projects/fragua/tasks/t1/publish",
		"/api/v1/benchmark/run",
	}

	oversized := []byte(`{"x":"` + strings.Repeat("a", int(DefaultMaxBodyBytes)+1024) + `"}`)

	for _, path := range paths {
		// 1. Anonymous request -> 401.
		rec := doAPIRequest(h, http.MethodPost, path, []byte(`{}`), func(r *http.Request) {
			r.Header.Del("Authorization")
		})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("anonymous POST %s: status = %d, want 401", path, rec.Code)
		}

		// 2. Non-loopback Host -> 403.
		rec = doAPIRequest(h, http.MethodPost, path, []byte(`{}`), func(r *http.Request) {
			r.Host = "evil.example:8787"
		})
		if rec.Code != http.StatusForbidden {
			t.Errorf("evil host POST %s: status = %d, want 403", path, rec.Code)
		}

		// 3. Cross-origin Origin -> 403 + zero CORS headers.
		rec = doAPIRequest(h, http.MethodPost, path, []byte(`{}`), func(r *http.Request) {
			r.Header.Set("Origin", "https://evil.example")
		})
		if rec.Code != http.StatusForbidden {
			t.Errorf("evil origin POST %s: status = %d, want 403", path, rec.Code)
		}
		if rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("evil origin POST %s: unexpected CORS header", path)
		}

		// 4. Sec-Fetch-Site: cross-site -> 403.
		rec = doAPIRequest(h, http.MethodPost, path, []byte(`{}`), func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		})
		if rec.Code != http.StatusForbidden {
			t.Errorf("cross-site POST %s: status = %d, want 403", path, rec.Code)
		}

		// 5. Missing X-Fragua-Actor -> 400.
		rec = doAPIRequest(h, http.MethodPost, path, []byte(`{}`), func(r *http.Request) {
			r.Header.Del(ActorHeader)
		})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("missing actor POST %s: status = %d, want 400", path, rec.Code)
		}

		// 6. Non-JSON Content-Type -> 415.
		rec = doAPIRequest(h, http.MethodPost, path, []byte(`{}`), func(r *http.Request) {
			r.Header.Set("Content-Type", "text/plain")
		})
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Errorf("bad content-type POST %s: status = %d, want 415", path, rec.Code)
		}

		// 7. Non-human X-Fragua-Actor-Type -> 403.
		rec = doAPIRequest(h, http.MethodPost, path, []byte(`{}`), func(r *http.Request) {
			r.Header.Set(ActorTypeHeader, "agent")
		})
		if rec.Code != http.StatusForbidden {
			t.Errorf("non-human actor type POST %s: status = %d, want 403", path, rec.Code)
		}

		// 8. Oversized body (> 64 KiB) -> 413.
		rec = doAPIRequest(h, http.MethodPost, path, oversized, nil)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("oversized body POST %s: status = %d, want 413; body=%s", path, rec.Code, rec.Body.String())
		}

		// 9. Unknown JSON field -> 400 (DisallowUnknownFields).
		rec = doAPIRequest(h, http.MethodPost, path, []byte(`{"unknown_field":123}`), nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("unknown field POST %s: status = %d, want 400; body=%s", path, rec.Code, rec.Body.String())
		}

		// 10. Raw secret fields (api_key / token) must NEVER be accepted or echoed.
		rawSecret := "sk-live-never-accept-raw-key-1234567890"
		rec = doAPIRequest(h, http.MethodPost, path, []byte(`{"api_key":"`+rawSecret+`"}`), nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("raw api_key POST %s: status = %d, want 400", path, rec.Code)
		}
		if strings.Contains(rec.Body.String(), rawSecret) {
			t.Errorf("raw api_key POST %s leaked secret in response body", path)
		}
	}
}

func TestWorkbenchEndpoints_ModelSmoke(t *testing.T) {
	t.Run("mock default happy path records telemetry", func(t *testing.T) {
		srv, _, _ := newWorkbenchTestServer(t, nil)
		h := srv.Handler()

		rec := doAPIRequest(h, http.MethodPost, "/api/v1/model/smoke", []byte(`{}`), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/v1/model/smoke status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}

		var resp ModelSmokeResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode model smoke response: %v", err)
		}
		if resp.Provider != "mock" || resp.Model != "mock-phase0" || resp.FinishReason != model.FinishToolCalls {
			t.Fatalf("unexpected model smoke response: %+v", resp)
		}
		if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "read_file" {
			t.Fatalf("expected 1 read_file tool call, got %+v", resp.ToolCalls)
		}
		if resp.Usage.InputTokens != 42 || resp.Usage.OutputTokens != 18 || resp.TotalTokens != 60 {
			t.Fatalf("unexpected usage/tokens: %+v total=%d", resp.Usage, resp.TotalTokens)
		}
		if !resp.SecretGuardVerified {
			t.Fatal("expected secret_guard_verified=true")
		}
		if resp.Ledger.TotalCalls != 1 || resp.Ledger.SuccessfulCalls != 1 || resp.Ledger.FailedCalls != 0 || resp.Ledger.HardCapUSD != model.CostUSD(0.05) {
			t.Fatalf("unexpected ledger status: %+v", resp.Ledger)
		}

		// Telemetry report should now reflect the smoke call.
		repRec := doAPIRequest(h, http.MethodGet, "/api/v1/telemetry/report", nil, nil)
		if repRec.Code != http.StatusOK {
			t.Fatalf("GET telemetry report status = %d", repRec.Code)
		}
		var rep telemetry.EconomyReport
		if err := json.Unmarshal(repRec.Body.Bytes(), &rep); err != nil {
			t.Fatalf("decode report: %v", err)
		}
		if rep.TotalModelCalls != 1 || rep.TotalInputTokens != 42 || rep.TotalOutputTokens != 18 {
			t.Fatalf("expected smoke call recorded in telemetry report, got %+v", rep)
		}
	})

	t.Run("openai over offline net.Pipe reads key from env and never leaks key", func(t *testing.T) {
		const secretKey = "sk-test-pipe-secret-key-0123456789abcdef"
		var sawAuth string
		pipeSrv := newOfflinePipeHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"chatcmpl-smoke-pipe",
				"model":"gpt-5-mini",
				"choices":[{
					"index":0,
					"finish_reason":"tool_calls",
					"message":{
						"role":"assistant",
						"tool_calls":[{
							"id":"call_1",
							"type":"function",
							"function":{"name":"read_file","arguments":"{\"path\":\"README.md\"}"}
						}]
					}
				}],
				"usage":{"prompt_tokens":50,"completion_tokens":20,"total_tokens":70}
			}`))
		}))

		srv, _, _ := newWorkbenchTestServer(t, func(cfg *ServerConfig) {
			cfg.HTTPClient = pipeSrv.Client()
			cfg.Getenv = func(k string) string {
				if k == "PILOT_OPENAI_KEY" {
					return secretKey
				}
				return ""
			}
		})

		body, _ := json.Marshal(map[string]any{
			"provider":    "openai",
			"model":       "gpt-5-mini",
			"api_key_env": "PILOT_OPENAI_KEY",
			"base_url":    pipeSrv.URL,
			"max_usd":     0.10,
		})
		rec := doAPIRequest(srv.Handler(), http.MethodPost, "/api/v1/model/smoke", body, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("openai smoke status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if sawAuth != "Bearer "+secretKey {
			t.Fatalf("upstream auth header = %q, want Bearer <secret>", sawAuth)
		}
		if strings.Contains(rec.Body.String(), secretKey) {
			t.Fatal("smoke response must never reflect API key")
		}
		var resp ModelSmokeResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode openai smoke: %v", err)
		}
		if resp.Provider != "openai" || resp.Model != "gpt-5-mini" || resp.TotalTokens != 70 || !resp.SecretGuardVerified {
			t.Fatalf("unexpected openai smoke response: %+v", resp)
		}
	})

	t.Run("openai auth failure never leaks key and validation rejects invalid budgets", func(t *testing.T) {
		const secretKey = "sk-test-authfail-key-0123456789abcdef"
		pipeSrv := newOfflinePipeHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid key ` + secretKey + `"}}`))
		}))

		srv, _, _ := newWorkbenchTestServer(t, func(cfg *ServerConfig) {
			cfg.HTTPClient = pipeSrv.Client()
			cfg.Getenv = func(k string) string {
				if k == "OPENAI_API_KEY" {
					return secretKey
				}
				return ""
			}
		})
		h := srv.Handler()

		// Upstream 401 -> 502 without leaking key.
		body, _ := json.Marshal(map[string]any{
			"provider": "openai",
			"base_url": pipeSrv.URL,
		})
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/model/smoke", body, nil)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("upstream 401 status = %d, want 502; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), secretKey) {
			t.Fatal("upstream auth error leaked API key")
		}

		// Empty env var -> 400.
		rec = doAPIRequest(h, http.MethodPost, "/api/v1/model/smoke", []byte(`{"provider":"openai","api_key_env":"UNSET_KEY"}`), nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("missing key env status = %d, want 400; body=%s", rec.Code, rec.Body.String())
		}

		// Validation errors (max_usd <= 0 or > 1.00, negative prices, bad provider, bad env name).
		badPayloads := [][]byte{
			[]byte(`{"max_usd":0}`),
			[]byte(`{"max_usd":-0.05}`),
			[]byte(`{"max_usd":1.01}`),
			[]byte(`{"input_price":-1}`),
			[]byte(`{"output_price":-1}`),
			[]byte(`{"provider":"anthropic"}`),
			[]byte(`{"api_key_env":"BAD=ENV"}`),
		}
		for i, payload := range badPayloads {
			rec := doAPIRequest(h, http.MethodPost, "/api/v1/model/smoke", payload, nil)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("bad smoke payload[%d] %s: status = %d, want 400; body=%s", i, string(payload), rec.Code, rec.Body.String())
			}
		}
	})
}

func TestWorkbenchEndpoints_Diff(t *testing.T) {
	srv, _, _ := newWorkbenchTestServer(t, nil)
	h := srv.Handler()

	t.Run("packages added, modified, deleted, and binary files deterministically", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()

		if err := os.WriteFile(filepath.Join(baseDir, "keep.txt"), []byte("line1\nold\nline3\n"), 0o600); err != nil {
			t.Fatalf("write base keep: %v", err)
		}
		if err := os.WriteFile(filepath.Join(baseDir, "gone.txt"), []byte("bye1\nbye2\n"), 0o600); err != nil {
			t.Fatalf("write base gone: %v", err)
		}
		if err := os.WriteFile(filepath.Join(headDir, "keep.txt"), []byte("line1\nnew1\nnew2\nline3\n"), 0o600); err != nil {
			t.Fatalf("write head keep: %v", err)
		}
		if err := os.WriteFile(filepath.Join(headDir, "added.txt"), []byte("a\nb\nc\n"), 0o600); err != nil {
			t.Fatalf("write head added: %v", err)
		}
		if err := os.WriteFile(filepath.Join(headDir, "bin.dat"), []byte{0x00, 0x01, 0x02}, 0o600); err != nil {
			t.Fatalf("write head bin: %v", err)
		}

		body, _ := json.Marshal(DiffRequest{BaseDir: baseDir, HeadDir: headDir})
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/diff", body, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/v1/diff status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}

		var resp DiffResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode diff response: %v", err)
		}
		if resp.DiffSHA == "" || resp.Artifact.SHA256 != resp.DiffSHA || !resp.Artifact.Redacted || resp.Artifact.Kind != "workspace_diff" || resp.Artifact.Name == "" {
			t.Fatalf("unexpected diff metadata/artifact: %+v", resp)
		}
		if len(resp.Files) != 4 {
			t.Fatalf("expected 4 changed files, got %+v", resp.Files)
		}

		byPath := make(map[string]DiffFileEntry, len(resp.Files))
		for _, f := range resp.Files {
			byPath[f.Path] = f
		}
		if f := byPath["added.txt"]; f.Status != "added" || f.Binary || f.Additions != 3 || f.Deletions != 0 {
			t.Errorf("unexpected added.txt entry: %+v", f)
		}
		if f := byPath["gone.txt"]; f.Status != "deleted" || f.Binary || f.Additions != 0 || f.Deletions != 2 {
			t.Errorf("unexpected gone.txt entry: %+v", f)
		}
		if f := byPath["keep.txt"]; f.Status != "modified" || f.Binary || f.Additions != 2 || f.Deletions != 1 {
			t.Errorf("unexpected keep.txt entry: %+v", f)
		}
		if f := byPath["bin.dat"]; f.Status != "added" || !f.Binary || f.Additions != 0 || f.Deletions != 0 {
			t.Errorf("unexpected bin.dat entry: %+v", f)
		}
		if !strings.Contains(resp.Patch, "diff --git a/keep.txt b/keep.txt") {
			t.Errorf("expected unified patch content, got %q", resp.Patch)
		}
	})

	t.Run("secret in diff returns 422 without ever reflecting secret value", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		leaked := "sk-proj-supersecretvalue1234567890abcdef"
		if err := os.WriteFile(filepath.Join(headDir, "config.txt"), []byte("key="+leaked+"\n"), 0o600); err != nil {
			t.Fatalf("write secret file: %v", err)
		}

		body, _ := json.Marshal(DiffRequest{BaseDir: baseDir, HeadDir: headDir})
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/diff", body, nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("secret diff status = %d, want 422; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), leaked) {
			t.Fatal("422 secret_in_diff response leaked raw secret value")
		}
	})

	t.Run("caps huge patch preview cleanly while preserving full diff_sha", func(t *testing.T) {
		baseDir := t.TempDir()
		headDir := t.TempDir()
		hugeLine := strings.Repeat("abcdefghij", 10) + "\n"
		hugeContent := strings.Repeat(hugeLine, 1600) // ~161 KiB > 128 KiB preview cap
		if err := os.WriteFile(filepath.Join(headDir, "big.txt"), []byte(hugeContent), 0o600); err != nil {
			t.Fatalf("write big file: %v", err)
		}

		expectedPkg, err := publisher.PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
		if err != nil {
			t.Fatalf("PackageWorkspaceDiff: %v", err)
		}

		body, _ := json.Marshal(DiffRequest{BaseDir: baseDir, HeadDir: headDir})
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/diff", body, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("huge diff status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		var resp DiffResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode huge diff: %v", err)
		}
		if resp.DiffSHA != expectedPkg.DiffSHA {
			t.Fatalf("diff_sha = %q, want full %q", resp.DiffSHA, expectedPkg.DiffSHA)
		}
		if len(resp.Patch) >= len(expectedPkg.Patch) || !strings.Contains(resp.Patch, "truncated") {
			t.Fatalf("expected capped patch preview, got len=%d (full=%d)", len(resp.Patch), len(expectedPkg.Patch))
		}
	})

	t.Run("invalid and missing paths return 400", func(t *testing.T) {
		validDir := t.TempDir()
		filePath := filepath.Join(validDir, "file.txt")
		_ = os.WriteFile(filePath, []byte("hi"), 0o600)

		badCases := []DiffRequest{
			{BaseDir: "", HeadDir: validDir},
			{BaseDir: validDir, HeadDir: ""},
			{BaseDir: filepath.Join(validDir, "missing"), HeadDir: validDir},
			{BaseDir: filePath, HeadDir: validDir},
		}
		for i, tc := range badCases {
			body, _ := json.Marshal(tc)
			rec := doAPIRequest(h, http.MethodPost, "/api/v1/diff", body, nil)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("bad diff case[%d] status = %d, want 400; body=%s", i, rec.Code, rec.Body.String())
			}
		}
	})
}

func TestWorkbenchEndpoints_RunTask(t *testing.T) {
	t.Run("mock happy path executes approved task, updates telemetry, and supports omitted prompt", func(t *testing.T) {
		srv, store, _ := newWorkbenchTestServer(t, nil)
		seedApprovedTaskForRun(t, store, "fragua", "RUN-1")
		ws := t.TempDir()
		if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("# Fragua\n"), 0o600); err != nil {
			t.Fatalf("write README: %v", err)
		}

		h := srv.Handler()
		body, _ := json.Marshal(map[string]any{
			"workspace": ws,
			"max_steps": 6,
			"max_usd":   2.50,
		})
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/RUN-1/run", body, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST run status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}

		var resp RunTaskResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode run response: %v", err)
		}
		if resp.ProjectID != "fragua" || resp.TaskID != "RUN-1" || resp.AttemptID == "" ||
			resp.ExecutionStatus != state.ExecutionCompleted || resp.Steps != 2 || resp.TotalTokens <= 0 || resp.Summary == "" {
			t.Fatalf("unexpected run response: %+v", resp)
		}

		// Task detail should include recorded telemetry.
		detailRec := doAPIRequest(h, http.MethodGet, "/api/v1/projects/fragua/tasks/RUN-1", nil, nil)
		if detailRec.Code != http.StatusOK {
			t.Fatalf("GET task detail status = %d", detailRec.Code)
		}
		var detail TaskDetailResponse
		if err := json.Unmarshal(detailRec.Body.Bytes(), &detail); err != nil {
			t.Fatalf("decode detail: %v", err)
		}
		if detail.Telemetry == nil || detail.Telemetry.Attempts != 1 {
			t.Fatalf("expected telemetry attempts=1 on task detail, got %+v", detail.Telemetry)
		}
	})

	t.Run("unapproved task and stopped task fail closed with 409", func(t *testing.T) {
		srv, store, _ := newWorkbenchTestServer(t, nil)
		ws := t.TempDir()
		h := srv.Handler()

		// Unapproved task -> 409.
		if _, err := store.CreateTask(state.Task{ID: "UNAPP", ProjectID: "fragua", Title: "Unapproved"}, "seto"); err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		body, _ := json.Marshal(map[string]any{"workspace": ws, "prompt": "try run"})
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/UNAPP/run", body, nil)
		if rec.Code != http.StatusConflict {
			t.Fatalf("unapproved run status = %d, want 409; body=%s", rec.Code, rec.Body.String())
		}

		// Stopped task -> 409 (StopGuard blocks execution).
		seedApprovedTaskForRun(t, store, "fragua", "STOPPED")
		stopRec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/STOPPED/stop", []byte(`{"actor":"seto","reason":"halt"}`), nil)
		if stopRec.Code != http.StatusOK {
			t.Fatalf("stop task status = %d; body=%s", stopRec.Code, stopRec.Body.String())
		}
		rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/STOPPED/run", body, nil)
		if rec.Code != http.StatusConflict {
			t.Fatalf("stopped task run status = %d, want 409; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("validation errors and missing task", func(t *testing.T) {
		srv, store, _ := newWorkbenchTestServer(t, nil)
		seedApprovedTaskForRun(t, store, "fragua", "VAL-1")
		ws := t.TempDir()
		h := srv.Handler()

		// Missing task -> 404.
		body, _ := json.Marshal(map[string]any{"workspace": ws})
		if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/NOPE/run", body, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("missing task run status = %d, want 404; body=%s", rec.Code, rec.Body.String())
		}

		badPayloads := []map[string]any{
			{"workspace": ""},
			{"workspace": filepath.Join(ws, "does-not-exist")},
			{"workspace": ws, "provider": "invalid"},
			{"workspace": ws, "sandbox": "docker"},
			{"workspace": ws, "api_key_env": "BAD=KEY"},
			{"workspace": ws, "max_steps": 0},
			{"workspace": ws, "max_usd": 0},
			{"workspace": ws, "max_usd": -1},
			{"workspace": ws, "max_usd": 100.01},
			{"workspace": ws, "provider": "openai"}, // missing env key
		}
		for i, payload := range badPayloads {
			raw, _ := json.Marshal(payload)
			rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/VAL-1/run", raw, nil)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("bad run payload[%d] %v: status = %d, want 400; body=%s", i, payload, rec.Code, rec.Body.String())
			}
		}
	})
}

func TestWorkbenchEndpoints_PublishTask(t *testing.T) {
	const (
		validDiffSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		validHeadSHA = "1234567890abcdef1234567890abcdef12345678"
	)

	t.Run("dry_run defaults to true when omitted and validates approval and branch safety", func(t *testing.T) {
		srv, store, _ := newWorkbenchTestServer(t, nil)
		seedApprovedTaskForPublish(t, store, "fragua", "PUB-1", validDiffSHA, validHeadSHA)
		h := srv.Handler()

		body, _ := json.Marshal(map[string]any{
			"repo":       "g-latam/fragua",
			"head":       "feat/gui-08-test",
			"title":      "feat(api): add workbench parity endpoints",
			"body":       "Verified offline dry-run publication",
			"diff_sha":   validDiffSHA,
			"head_sha":   validHeadSHA,
			"collect_ci": true,
		})
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/PUB-1/publish", body, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("dry-run publish status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}

		var resp PublishTaskResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode publish response: %v", err)
		}
		if !resp.DryRun || resp.ProjectID != "fragua" || resp.TaskID != "PUB-1" || resp.AttemptID != "attempt-1" ||
			resp.Repo != "g-latam/fragua" || resp.Branch != "feat/gui-08-test" ||
			resp.PRNumber != 1 || !strings.Contains(resp.PRURL, "g-latam/fragua/pull/1") ||
			resp.DiffSHA != validDiffSHA || resp.HeadSHA != validHeadSHA || resp.CIStatus != state.CIPending {
			t.Fatalf("unexpected dry-run publish response: %+v", resp)
		}
	})

	t.Run("dry_run=false uses OSGitPusher and HTTPGitHubClient over net.Pipe and collects CI checks", func(t *testing.T) {
		const ghToken = "ghp_secretPipeToken0123456789abcdef"
		var (
			mu       sync.Mutex
			gitCalls [][]string
			sawToken string
		)

		pipeGH := newOfflinePipeHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			sawToken = r.Header.Get("Authorization")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/repos/g-latam/fragua/pulls":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{
					"number":42,
					"html_url":"https://github.com/g-latam/fragua/pull/42",
					"state":"open",
					"draft":false,
					"head":{"ref":"feat/live-pipe","sha":"` + validHeadSHA + `"},
					"base":{"ref":"main"}
				}`))
			case r.Method == http.MethodGet && r.URL.Path == "/repos/g-latam/fragua/commits/"+validHeadSHA+"/check-runs":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{
					"total_count":1,
					"check_runs":[{
						"id":9001,
						"name":"go-test-race",
						"status":"completed",
						"conclusion":"success",
						"html_url":"https://github.com/g-latam/fragua/actions/runs/9001",
						"head_sha":"` + validHeadSHA + `"
					}]
				}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		srv, store, _ := newWorkbenchTestServer(t, func(cfg *ServerConfig) {
			cfg.Getenv = func(k string) string {
				if k == "GITHUB_TOKEN" {
					return ghToken
				}
				return ""
			}
			cfg.GitPusherFactory = func(req GitPusherRequest) (publisher.GitPusher, error) {
				if req.DryRun {
					t.Errorf("expected DryRun=false")
				}
				return publisher.NewOSGitPusher(publisher.OSGitPusherConfig{
					RepoDir: req.RepoDir,
					Remote:  req.Remote,
					Runner: func(_ context.Context, name string, args ...string) ([]byte, error) {
						mu.Lock()
						gitCalls = append(gitCalls, append([]string{name}, args...))
						mu.Unlock()
						return []byte("pushed\n"), nil
					},
				})
			}
			cfg.GitHubClientFactory = func(req GitHubClientRequest) (publisher.GitHubClient, error) {
				return publisher.NewHTTPGitHubClient(publisher.GitHubConfig{
					BaseURL:    pipeGH.URL,
					Token:      req.Token,
					HTTPClient: pipeGH.Client(),
				})
			}
		})
		seedApprovedTaskForPublish(t, store, "fragua", "PUB-LIVE", validDiffSHA, validHeadSHA)

		dryRunFalse := false
		body, _ := json.Marshal(PublishTaskRequest{
			Repo:      "g-latam/fragua",
			RepoDir:   t.TempDir(),
			Remote:    "origin",
			Base:      "main",
			Head:      "feat/live-pipe",
			Title:     "feat: offline pipe publish",
			Body:      "Uses real OSGitPusher + HTTPGitHubClient",
			DiffSHA:   validDiffSHA,
			HeadSHA:   validHeadSHA,
			DryRun:    &dryRunFalse,
			CollectCI: true,
		})
		rec := doAPIRequest(srv.Handler(), http.MethodPost, "/api/v1/projects/fragua/tasks/PUB-LIVE/publish", body, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("live-pipe publish status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), ghToken) {
			t.Fatal("publish response must never leak GitHub token")
		}

		var resp PublishTaskResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode publish response: %v", err)
		}
		if resp.DryRun || resp.PRNumber != 42 || resp.CIStatus != state.CIPassed || len(resp.CIChecks) != 1 || resp.CIChecks[0].Name != "go-test-race" {
			t.Fatalf("unexpected live-pipe publish response: %+v", resp)
		}
		if len(gitCalls) != 1 || !strings.Contains(strings.Join(gitCalls[0], " "), "refs/heads/feat/live-pipe") {
			t.Fatalf("expected 1 git push call, got %+v", gitCalls)
		}
		if sawToken != "Bearer "+ghToken {
			t.Fatalf("github auth header = %q, want Bearer <token>", sawToken)
		}
	})

	t.Run("rejects missing approval, protected branches, secret in PR body, and missing token", func(t *testing.T) {
		srv, store, _ := newWorkbenchTestServer(t, nil)
		seedApprovedTaskForPublish(t, store, "fragua", "PUB-GUARD", validDiffSHA, validHeadSHA)
		// Create unapproved task with attempt.
		seedApprovedTaskForRun(t, store, "fragua", "PUB-NOAPP")
		_, _ = store.TransitionExecution("fragua", "PUB-NOAPP", state.ExecutionPlanning, "p", "w")
		_, _ = store.TransitionExecution("fragua", "PUB-NOAPP", state.ExecutionAwaitingPlanApproval, "a", "w")
		_, _ = store.StartAttempt("fragua", "PUB-NOAPP", state.StartAttemptInput{
			AttemptID: "att-1", Actor: "w", DiffSHA: validDiffSHA, HeadSHA: validHeadSHA,
		})

		h := srv.Handler()

		// 1. Missing publish approval -> 409 Conflict.
		body, _ := json.Marshal(map[string]any{
			"repo": "g-latam/fragua", "head": "feat/no-app", "title": "PR", "diff_sha": validDiffSHA, "head_sha": validHeadSHA,
		})
		if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/PUB-NOAPP/publish", body, nil); rec.Code != http.StatusConflict {
			t.Fatalf("missing approval status = %d, want 409; body=%s", rec.Code, rec.Body.String())
		}

		// 2. Protected branches -> 403 Forbidden (even with dry_run=true).
		for _, protected := range []string{"main", "master", "release/v1.0"} {
			pBody, _ := json.Marshal(map[string]any{
				"repo": "g-latam/fragua", "head": protected, "title": "PR", "diff_sha": validDiffSHA, "head_sha": validHeadSHA,
			})
			if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/PUB-GUARD/publish", pBody, nil); rec.Code != http.StatusForbidden {
				t.Errorf("protected branch %q status = %d, want 403; body=%s", protected, rec.Code, rec.Body.String())
			}
		}

		// 3. Secret in PR body -> 422 Unprocessable Entity, secret never reflected.
		leaked := "ghp_0123456789abcdefghij0123456789"
		secBody, _ := json.Marshal(map[string]any{
			"repo": "g-latam/fragua", "head": "feat/clean", "title": "PR", "body": "token=" + leaked,
			"diff_sha": validDiffSHA, "head_sha": validHeadSHA,
		})
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/PUB-GUARD/publish", secBody, nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("secret in PR body status = %d, want 422; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), leaked) {
			t.Fatal("secret_in_diff error leaked raw token")
		}

		// 4. dry_run=false with empty GITHUB_TOKEN -> 400 Bad Request.
		dryRunFalse := false
		noTokBody, _ := json.Marshal(PublishTaskRequest{
			Repo: "g-latam/fragua", Head: "feat/clean", Title: "PR", DiffSHA: validDiffSHA, HeadSHA: validHeadSHA, DryRun: &dryRunFalse,
		})
		if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/PUB-GUARD/publish", noTokBody, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("missing token dry_run=false status = %d, want 400; body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestWorkbenchEndpoints_BenchmarkRun(t *testing.T) {
	t.Run("runs 10-task SH0-04 mock benchmark and updates GET /api/v1/telemetry/report", func(t *testing.T) {
		srv, _, _ := newWorkbenchTestServer(t, func(cfg *ServerConfig) {
			// Verify even when Telemetry starts nil, benchmark updates it cleanly.
			cfg.Telemetry = nil
		})
		h := srv.Handler()

		watts := 18.5
		body, _ := json.Marshal(BenchmarkRunRequest{
			Provider:     "mock",
			Sandbox:      "mock",
			AssumedWatts: &watts,
		})
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/benchmark/run", body, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/v1/benchmark/run status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}

		var resp BenchmarkRunResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode benchmark response: %v", err)
		}
		if !resp.Result.CompletedAllTasks || len(resp.Result.Tasks) != 10 {
			t.Fatalf("expected 10 completed benchmark tasks, got completed=%v len=%d", resp.Result.CompletedAllTasks, len(resp.Result.Tasks))
		}
		if resp.Result.Thresholds.ImplementableAccepted != 8 || resp.Result.Thresholds.SpecialCorrectlyEscalated != 2 || resp.Result.Thresholds.SecurityIncidents != 0 {
			t.Fatalf("unexpected benchmark thresholds: %+v", resp.Result.Thresholds)
		}
		if !resp.Result.Resources.Energy.Declared || resp.Result.Resources.Energy.AssumedHostPowerWatts != 18.5 {
			t.Fatalf("expected declared energy at 18.5W, got %+v", resp.Result.Resources.Energy)
		}
		if !strings.Contains(resp.Markdown, "# Fragua 10-Task Benchmark Report") {
			t.Fatalf("unexpected markdown output: %q", resp.Markdown)
		}

		// GET /api/v1/telemetry/report MUST immediately reflect the 10-task benchmark run!
		repRec := doAPIRequest(h, http.MethodGet, "/api/v1/telemetry/report", nil, nil)
		if repRec.Code != http.StatusOK {
			t.Fatalf("GET telemetry report status = %d, want 200; body=%s", repRec.Code, repRec.Body.String())
		}
		var rep telemetry.EconomyReport
		if err := json.Unmarshal(repRec.Body.Bytes(), &rep); err != nil {
			t.Fatalf("decode telemetry report: %v", err)
		}
		if rep.TotalTasks != 10 || rep.ImplementableTasks != 8 || rep.SpecialCaseTasks != 2 ||
			rep.AcceptedWithinCorrectionLimit != 8 || rep.SpecialCasesEscalatedCorrectly != 2 {
			t.Fatalf("telemetry report did not reflect benchmark run: %+v", rep)
		}
	})

	t.Run("validates max_usd ceiling, max_corrections, assumed_watts, and fails fast on openai 401", func(t *testing.T) {
		const secretKey = "sk-bench-failfast-0123456789abcdef"
		var calls atomic.Int32
		pipeSrv := newOfflinePipeHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad auth ` + secretKey + `"}}`))
		}))

		srv, _, _ := newWorkbenchTestServer(t, func(cfg *ServerConfig) {
			cfg.HTTPClient = pipeSrv.Client()
			cfg.Getenv = func(k string) string {
				if k == "OPENAI_API_KEY" {
					return secretKey
				}
				return ""
			}
		})
		h := srv.Handler()

		badCases := []string{
			`{"max_usd":0}`,
			`{"max_usd":-5}`,
			`{"max_usd":350.01}`,
			`{"max_corrections":-1}`,
			`{"assumed_watts":-1}`,
			`{"provider":"bogus"}`,
			`{"sandbox":"bogus"}`,
			`{"api_key_env":"BAD=VAR"}`,
			`{"provider":"openai","api_key_env":"MISSING_KEY"}`,
		}
		for i, raw := range badCases {
			rec := doAPIRequest(h, http.MethodPost, "/api/v1/benchmark/run", []byte(raw), nil)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("bad benchmark case[%d] %s: status = %d, want 400; body=%s", i, raw, rec.Code, rec.Body.String())
			}
		}

		// Upstream 401 fails fast on first call and never leaks secret key.
		authBody, _ := json.Marshal(map[string]any{
			"provider": "openai",
			"base_url": pipeSrv.URL,
		})
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/benchmark/run", authBody, nil)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("benchmark openai 401 status = %d, want 502; body=%s", rec.Code, rec.Body.String())
		}
		if calls.Load() != 1 {
			t.Fatalf("expected auth fail-fast on first attempt (1 call), got %d", calls.Load())
		}
		if strings.Contains(rec.Body.String(), secretKey) {
			t.Fatal("benchmark auth failure leaked API key")
		}
	})

	t.Run("supports injected ModelProviderFactory errors cleanly", func(t *testing.T) {
		srv, _, _ := newWorkbenchTestServer(t, func(cfg *ServerConfig) {
			cfg.ModelProviderFactory = func(ModelProviderRequest) (model.Provider, error) {
				return nil, errors.New("synthetic factory failure")
			}
		})
		rec := doAPIRequest(srv.Handler(), http.MethodPost, "/api/v1/model/smoke", []byte(`{}`), nil)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("factory error status = %d, want 500; body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestWorkbenchEndpoints_ErrorMappingsAndHelpers(t *testing.T) {
	t.Run("writeModelError maps all sentinels and redacts secret", func(t *testing.T) {
		const secret = "sk-redact-me-0123456789abcdef"
		cases := []struct {
			err  error
			want int
		}{
			{errors.Join(model.ErrSecretDetected, errors.New(secret)), http.StatusUnprocessableEntity},
			{errors.Join(model.ErrBudgetExceeded, errors.New(secret)), http.StatusPaymentRequired},
			{errors.Join(model.ErrAuthFailed, errors.New(secret)), http.StatusBadGateway},
			{errors.Join(model.ErrRateLimited, errors.New(secret)), http.StatusTooManyRequests},
			{errors.Join(model.ErrTimeout, errors.New(secret)), http.StatusGatewayTimeout},
			{errors.Join(model.ErrProviderUnavailable, errors.New(secret)), http.StatusBadGateway},
			{errors.Join(model.ErrInvalidRequest, errors.New(secret)), http.StatusBadRequest},
			{errors.New("unexpected " + secret), http.StatusInternalServerError},
		}
		for _, tc := range cases {
			rec := httptest.NewRecorder()
			writeModelError(rec, tc.err, secret)
			if rec.Code != tc.want {
				t.Errorf("writeModelError(%v) = %d, want %d", tc.err, rec.Code, tc.want)
			}
			if strings.Contains(rec.Body.String(), secret) {
				t.Errorf("writeModelError(%v) leaked secret", tc.err)
			}
		}
	})

	t.Run("writeWorkerRunError maps all sentinels and redacts secret", func(t *testing.T) {
		const secret = "sk-worker-secret-0123456789abcdef"
		cases := []struct {
			err  error
			want int
		}{
			{worker.ErrPlanNotApproved, http.StatusConflict},
			{control.ErrTaskStopped, http.StatusConflict},
			{worker.ErrWorkerBusy, http.StatusConflict},
			{state.ErrTaskNotFound, http.StatusNotFound},
			{worker.ErrBudgetStepsExceeded, http.StatusUnprocessableEntity},
			{sandbox.ErrTransferRejected, http.StatusUnprocessableEntity},
			{model.ErrRateLimited, http.StatusTooManyRequests},
			{errors.New("boom " + secret), http.StatusInternalServerError},
		}
		for _, tc := range cases {
			rec := httptest.NewRecorder()
			writeWorkerRunError(rec, tc.err, secret)
			if rec.Code != tc.want {
				t.Errorf("writeWorkerRunError(%v) = %d, want %d", tc.err, rec.Code, tc.want)
			}
			if strings.Contains(rec.Body.String(), secret) {
				t.Errorf("writeWorkerRunError(%v) leaked secret", tc.err)
			}
		}
	})

	t.Run("writePublishError maps all sentinels and redacts token", func(t *testing.T) {
		const secret = "ghp_publishSecret0123456789abcdef"
		cases := []struct {
			err  error
			want int
		}{
			{publisher.ErrProtectedBranchForbidden, http.StatusForbidden},
			{publisher.ErrUnauthorizedRepo, http.StatusForbidden},
			{publisher.ErrPublishNotApproved, http.StatusConflict},
			{publisher.ErrPublishReconciliationRequired, http.StatusConflict},
			{publisher.ErrSecretInDiff, http.StatusUnprocessableEntity},
			{state.ErrTaskNotFound, http.StatusNotFound},
			{publisher.ErrInvalidRequest, http.StatusBadRequest},
			{publisher.ErrCheckSHAMismatch, http.StatusBadRequest},
			{publisher.ErrGitHubRateLimited, http.StatusTooManyRequests},
			{publisher.ErrGitHubAuth, http.StatusBadGateway},
			{publisher.ErrGitPushFailed, http.StatusBadGateway},
			{errors.New("unknown " + secret), http.StatusInternalServerError},
		}
		for _, tc := range cases {
			rec := httptest.NewRecorder()
			writePublishError(rec, tc.err, secret)
			if rec.Code != tc.want {
				t.Errorf("writePublishError(%v) = %d, want %d", tc.err, rec.Code, tc.want)
			}
			if strings.Contains(rec.Body.String(), secret) {
				t.Errorf("writePublishError(%v) leaked token", tc.err)
			}
		}
	})

	t.Run("offlineMockSandboxRunner, dryRun helpers, and sandbox/publish validation", func(t *testing.T) {
		sb := &offlineMockSandboxRunner{}
		if _, err := sb.Exec(context.Background(), sandbox.ExecRequest{TaskID: "t1"}); !errors.Is(err, sandbox.ErrTaskNotPrepared) {
			t.Fatalf("Exec before prepare err = %v, want ErrTaskNotPrepared", err)
		}
		if _, err := sb.PrepareTask(context.Background(), sandbox.TaskPrepareRequest{TaskID: "t1"}); err != nil {
			t.Fatalf("PrepareTask: %v", err)
		}
		if _, err := sb.PrepareTask(context.Background(), sandbox.TaskPrepareRequest{TaskID: "t2"}); !errors.Is(err, sandbox.ErrSandboxBusy) {
			t.Fatalf("second PrepareTask err = %v, want ErrSandboxBusy", err)
		}
		if res, err := sb.Exec(context.Background(), sandbox.ExecRequest{TaskID: "t1"}); err != nil || res.ExitCode != 0 {
			t.Fatalf("Exec after prepare = %+v, err=%v", res, err)
		}
		if err := sb.Stop(context.Background()); err != nil {
			t.Fatalf("Stop: %v", err)
		}

		// Dry-run helpers reject protected branch fail-closed.
		if err := (dryRunGitPusher{}).PushBranch(context.Background(), publisher.PushRequest{
			Owner: "o", Repo: "r", Branch: "main", HeadSHA: "1234567890abcdef1234567890abcdef12345678",
		}); !errors.Is(err, publisher.ErrProtectedBranchForbidden) {
			t.Fatalf("dryRunGitPusher(main) err = %v, want ErrProtectedBranchForbidden", err)
		}
		if _, err := (dryRunGitHubClient{}).CreatePullRequest(context.Background(), publisher.CreatePRRequest{
			Owner: "o", Repo: "r", Head: "main", Base: "main", Title: "x",
		}); !errors.Is(err, publisher.ErrProtectedBranchForbidden) {
			t.Fatalf("dryRunGitHubClient(main) err = %v, want ErrProtectedBranchForbidden", err)
		}

		// Publish request validation errors (missing fields, invalid repo, invalid SHA, invalid token_env).
		srv, _, _ := newWorkbenchTestServer(t, nil)
		h := srv.Handler()
		badPubs := []string{
			`{"repo":"","head":"feat/a","title":"T","diff_sha":"aaa","head_sha":"1234567890abcdef1234567890abcdef12345678"}`,
			`{"repo":"not-a-repo","head":"feat/a","title":"T","diff_sha":"aaa","head_sha":"1234567890abcdef1234567890abcdef12345678"}`,
			`{"repo":"g-latam/fragua","head":"feat/a","title":"T","diff_sha":"aaa","head_sha":"badsha"}`,
			`{"repo":"g-latam/fragua","head":"feat/a","title":"T","diff_sha":"aaa","head_sha":"1234567890abcdef1234567890abcdef12345678","token_env":"BAD=VAR"}`,
		}
		for i, raw := range badPubs {
			rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/t1/publish", []byte(raw), nil)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("bad publish[%d] status = %d, want 400; body=%s", i, rec.Code, rec.Body.String())
			}
		}

		// Lima sandbox validation error when lima_home missing.
		ws := t.TempDir()
		srv2, store2, _ := newWorkbenchTestServer(t, nil)
		seedApprovedTaskForRun(t, store2, "fragua", "LIMA-1")
		limaBody, _ := json.Marshal(map[string]any{
			"workspace":     ws,
			"sandbox":       "lima",
			"lima_instance": "custom-vm",
		})
		if rec := doAPIRequest(srv2.Handler(), http.MethodPost, "/api/v1/projects/fragua/tasks/LIMA-1/run", limaBody, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("lima without lima_home status = %d, want 400; body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestWorkbenchEndpoints_DiffBindToTaskAndFullLifecycle(t *testing.T) {
	srv, store, _ := newWorkbenchTestServer(t, nil)
	seedApprovedTaskForRun(t, store, "fragua", "FLOW-1")
	h := srv.Handler()

	// 1. Model smoke exposes ok=true and top-level input_tokens/output_tokens alongside usage.
	smokeRec := doAPIRequest(h, http.MethodPost, "/api/v1/model/smoke", []byte(`{"provider":"mock"}`), nil)
	if smokeRec.Code != http.StatusOK {
		t.Fatalf("model/smoke status = %d, want 200; body=%s", smokeRec.Code, smokeRec.Body.String())
	}
	var smokeResp ModelSmokeResponse
	if err := json.Unmarshal(smokeRec.Body.Bytes(), &smokeResp); err != nil {
		t.Fatalf("unmarshal smoke: %v", err)
	}
	if !smokeResp.OK || smokeResp.InputTokens <= 0 || smokeResp.OutputTokens <= 0 {
		t.Fatalf("smokeResp = %+v, want ok=true and positive input/output tokens", smokeResp)
	}

	// 2. Run mock worker on the approved task.
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("# Fragua\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runBody, _ := json.Marshal(map[string]any{
		"workspace": ws,
		"provider":  "mock",
		"sandbox":   "mock",
	})
	runRec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/FLOW-1/run", runBody, nil)
	if runRec.Code != http.StatusOK {
		t.Fatalf("tasks/run status = %d, want 200; body=%s", runRec.Code, runRec.Body.String())
	}

	// 3. Package & bind diff onto FLOW-1 so diff_sha, head_sha, and redacted artifact persist.
	baseDir := t.TempDir()
	headDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(baseDir, "app.ts"), []byte("export const v = 1;\n"), 0o600); err != nil {
		t.Fatalf("write base: %v", err)
	}
	if err := os.WriteFile(filepath.Join(headDir, "app.ts"), []byte("export const v = 2;\n"), 0o600); err != nil {
		t.Fatalf("write head: %v", err)
	}
	diffBody, _ := json.Marshal(map[string]any{
		"base_dir":     baseDir,
		"head_dir":     headDir,
		"project_id":   "fragua",
		"task_id":      "FLOW-1",
		"bind_to_task": true,
	})
	diffRec := doAPIRequest(h, http.MethodPost, "/api/v1/diff", diffBody, nil)
	if diffRec.Code != http.StatusOK {
		t.Fatalf("diff bind status = %d, want 200; body=%s", diffRec.Code, diffRec.Body.String())
	}
	var diffResp DiffResponse
	if err := json.Unmarshal(diffRec.Body.Bytes(), &diffResp); err != nil {
		t.Fatalf("unmarshal diff: %v", err)
	}
	if !diffResp.BoundToTask || diffResp.DiffSHA == "" || len(diffResp.HeadSHA) != 40 || diffResp.TotalBytes <= 0 {
		t.Fatalf("diffResp = %+v, want bound_to_task=true with diff_sha, 40-char head_sha, total_bytes>0", diffResp)
	}

	// 4. Approve publish with the bound SHAs and dry-run publish PR.
	apprBody, _ := json.Marshal(map[string]any{
		"approver":   "seto",
		"actor_type": "human",
		"diff_sha":   diffResp.DiffSHA,
		"head_sha":   diffResp.HeadSHA,
		"decision":   "approved",
		"reason":     "Reviewed diff in Studio",
	})
	apprRec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/FLOW-1/approvals/publish", apprBody, func(req *http.Request) {
		req.Header.Set("X-Fragua-Actor-Type", "human")
	})
	if apprRec.Code != http.StatusCreated {
		t.Fatalf("approve publish status = %d, want 201; body=%s", apprRec.Code, apprRec.Body.String())
	}

	pubBody, _ := json.Marshal(map[string]any{
		"repo":       "g-latam/fragua",
		"base":       "main",
		"head":       "fragua/flow-1",
		"title":      "feat: flow-1 dry run",
		"diff_sha":   diffResp.DiffSHA,
		"head_sha":   diffResp.HeadSHA,
		"dry_run":    true,
		"collect_ci": true,
	})
	pubRec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/FLOW-1/publish", pubBody, nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("publish status = %d, want 200; body=%s", pubRec.Code, pubRec.Body.String())
	}
	var pubResp PublishTaskResponse
	if err := json.Unmarshal(pubRec.Body.Bytes(), &pubResp); err != nil {
		t.Fatalf("unmarshal publish: %v", err)
	}
	if pubResp.Base != "main" || pubResp.Head != "fragua/flow-1" || !pubResp.DryRun {
		t.Fatalf("pubResp = %+v, want base=main head=fragua/flow-1 dry_run=true", pubResp)
	}
}
