package api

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

	"github.com/g-latam/fragua/internal/control"
	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/recovery"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
)

type stubProcessInspector struct {
	alive map[int]bool
}

func (s *stubProcessInspector) IsProcessAlive(_ context.Context, pid int) (bool, error) {
	return s.alive[pid], nil
}

func (s *stubProcessInspector) TerminateProcess(_ context.Context, pid int) error {
	s.alive[pid] = false
	return nil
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

func newFullGUITestServer(
	t *testing.T,
	clock func() time.Time,
	collector *telemetry.Collector,
	sb sandbox.Runner,
) (*Server, *state.FileStore, string) {
	t.Helper()
	stateDir := t.TempDir()
	if clock == nil {
		fixed := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		clock = func() time.Time { return fixed }
	}
	store, err := state.NewFileStore(stateDir, state.WithClock(clock))
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}
	checkpoints, err := recovery.NewCheckpointStore(stateDir, recovery.WithCheckpointClock(clock))
	if err != nil {
		t.Fatalf("NewCheckpointStore failed: %v", err)
	}
	reconciler, err := recovery.NewReconciler(store, checkpoints, sb, &stubProcessInspector{alive: map[int]bool{}}, clock)
	if err != nil {
		t.Fatalf("NewReconciler failed: %v", err)
	}
	stopCtrl, err := control.NewStopController(control.StopControllerConfig{
		Store:    store,
		LatchDir: stateDir,
		Sandbox:  sb,
		Clock:    clock,
	})
	if err != nil {
		t.Fatalf("NewStopController failed: %v", err)
	}

	srv, err := NewServer(ServerConfig{
		Addr:           "127.0.0.1:8787",
		Auth:           AuthConfig{BearerToken: testBearerToken},
		Store:          store,
		Telemetry:      collector,
		StateDir:       stateDir,
		ManifestPath:   filepath.Join("..", "..", "infra", "lima", "factory.yaml"),
		FactoryCtlPath: filepath.Join("..", "..", "infra", "lima", "factoryctl"),
		Reconciler:     reconciler,
		StopController: stopCtrl,
		Clock:          clock,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	return srv, store, stateDir
}

func TestGUIEndpoints_SecurityDefenses(t *testing.T) {
	srv, store, _ := newFullGUITestServer(t, nil, nil, nil)
	if _, err := store.CreateTask(state.Task{
		ID:        "t1",
		ProjectID: "fragua",
		Title:     "Security check task",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	h := srv.Handler()

	allEndpoints := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/doctor"},
		{http.MethodGet, "/api/v1/projects"},
		{http.MethodPost, "/api/v1/projects/fragua/tasks"},
		{http.MethodPost, "/api/v1/projects/fragua/tasks/t1/plans"},
		{http.MethodPost, "/api/v1/projects/fragua/tasks/t1/stop"},
		{http.MethodPost, "/api/v1/projects/fragua/reconcile"},
		{http.MethodGet, "/api/v1/telemetry/report"},
	}

	for _, ep := range allEndpoints {
		// 1. Anonymous request -> 401 Unauthorized.
		rec := doAPIRequest(h, ep.method, ep.path, []byte(`{}`), func(r *http.Request) {
			r.Header.Del("Authorization")
		})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("anonymous %s %s: status = %d, want 401", ep.method, ep.path, rec.Code)
		}
		if rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("anonymous %s %s: missing WWW-Authenticate header", ep.method, ep.path)
		}

		// 2. Non-loopback Host (DNS rebinding) -> 403 Forbidden.
		rec = doAPIRequest(h, ep.method, ep.path, []byte(`{}`), func(r *http.Request) {
			r.Host = "evil.example:8787"
		})
		if rec.Code != http.StatusForbidden {
			t.Errorf("evil Host %s %s: status = %d, want 403", ep.method, ep.path, rec.Code)
		}

		// 3. Cross-origin Origin -> 403 Forbidden and zero CORS headers.
		rec = doAPIRequest(h, ep.method, ep.path, []byte(`{}`), func(r *http.Request) {
			r.Header.Set("Origin", "https://evil.example")
		})
		if rec.Code != http.StatusForbidden {
			t.Errorf("cross-origin %s %s: status = %d, want 403", ep.method, ep.path, rec.Code)
		}
		if rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("cross-origin %s %s: unexpected CORS header", ep.method, ep.path)
		}

		// 4. Sec-Fetch-Site: cross-site -> 403 Forbidden.
		rec = doAPIRequest(h, ep.method, ep.path, []byte(`{}`), func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		})
		if rec.Code != http.StatusForbidden {
			t.Errorf("cross-site %s %s: status = %d, want 403", ep.method, ep.path, rec.Code)
		}
	}

	postEndpoints := []string{
		"/api/v1/projects/fragua/tasks",
		"/api/v1/projects/fragua/tasks/t1/plans",
		"/api/v1/projects/fragua/tasks/t1/stop",
		"/api/v1/projects/fragua/reconcile",
	}

	oversized := []byte(`{"x":"` + strings.Repeat("a", int(DefaultMaxBodyBytes)+1024) + `"}`)
	for _, path := range postEndpoints {
		// Missing X-Fragua-Actor -> 400.
		rec := doAPIRequest(h, http.MethodPost, path, []byte(`{}`), func(r *http.Request) {
			r.Header.Del(ActorHeader)
		})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("missing actor POST %s: status = %d, want 400", path, rec.Code)
		}

		// Non-JSON Content-Type -> 415.
		rec = doAPIRequest(h, http.MethodPost, path, []byte(`{}`), func(r *http.Request) {
			r.Header.Set("Content-Type", "text/plain")
		})
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Errorf("bad content-type POST %s: status = %d, want 415", path, rec.Code)
		}

		// Non-human X-Fragua-Actor-Type -> 403.
		rec = doAPIRequest(h, http.MethodPost, path, []byte(`{}`), func(r *http.Request) {
			r.Header.Set(ActorTypeHeader, "agent")
		})
		if rec.Code != http.StatusForbidden {
			t.Errorf("non-human header POST %s: status = %d, want 403", path, rec.Code)
		}

		// Oversized body (> 64 KiB) -> 413.
		rec = doAPIRequest(h, http.MethodPost, path, oversized, nil)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("oversized body POST %s: status = %d, want 413; body=%s", path, rec.Code, rec.Body.String())
		}

		// Unknown JSON field -> 400.
		rec = doAPIRequest(h, http.MethodPost, path, []byte(`{"unknown_field":123}`), nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("unknown field POST %s: status = %d, want 400; body=%s", path, rec.Code, rec.Body.String())
		}
	}
}

func TestGUIEndpoints_Doctor(t *testing.T) {
	t.Run("passes against repo manifest and executable factoryctl", func(t *testing.T) {
		srv, _, _ := newFullGUITestServer(t, nil, nil, nil)
		rec := doAPIRequest(srv.Handler(), http.MethodGet, "/api/v1/doctor", nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/doctor status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		var resp DoctorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode doctor response: %v", err)
		}
		if !resp.OK {
			t.Fatalf("expected doctor ok=true, got %+v", resp)
		}
		if len(resp.Checks) != 2 || !resp.Checks[0].Passed || !resp.Checks[1].Passed {
			t.Fatalf("expected 2 passing checks, got %+v", resp.Checks)
		}
		if resp.Runtime.Driver != "vz" || resp.Runtime.Arch != "aarch64" ||
			resp.Runtime.CPUs != 4 || resp.Runtime.Memory != "6GiB" ||
			resp.Runtime.Disk != "40GiB" || resp.Runtime.Concurrency != 1 {
			t.Fatalf("unexpected runtime profile: %+v", resp.Runtime)
		}
	})

	t.Run("reports failures cleanly on bad manifest and non-executable or directory factoryctl", func(t *testing.T) {
		tmp := t.TempDir()
		badManifest := filepath.Join(tmp, "bad.yaml")
		if err := os.WriteFile(badManifest, []byte("vmType: qemu\ncpus: 16\n"), 0o600); err != nil {
			t.Fatalf("write bad manifest: %v", err)
		}
		nonExec := filepath.Join(tmp, "factoryctl")
		if err := os.WriteFile(nonExec, []byte("#!/bin/sh\n"), 0o644); err != nil {
			t.Fatalf("write non-exec: %v", err)
		}

		store, err := state.NewFileStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		srv, err := NewServer(ServerConfig{
			Auth:           AuthConfig{BearerToken: testBearerToken},
			Store:          store,
			ManifestPath:   badManifest,
			FactoryCtlPath: nonExec,
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}

		rec := doAPIRequest(srv.Handler(), http.MethodGet, "/api/v1/doctor", nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var resp DoctorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode doctor response: %v", err)
		}
		if resp.OK {
			t.Fatalf("expected doctor ok=false, got %+v", resp)
		}
		if len(resp.Checks) != 2 || resp.Checks[0].Passed || resp.Checks[1].Passed {
			t.Fatalf("expected both checks to fail, got %+v", resp.Checks)
		}

		// Directory as factoryctl also fails cleanly.
		srvDir, err := NewServer(ServerConfig{
			Auth:           AuthConfig{BearerToken: testBearerToken},
			Store:          store,
			ManifestPath:   filepath.Join(tmp, "missing.yaml"),
			FactoryCtlPath: tmp,
		})
		if err != nil {
			t.Fatalf("NewServer dir: %v", err)
		}
		rec = doAPIRequest(srvDir.Handler(), http.MethodGet, "/api/v1/doctor", nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("dir doctor status = %d, want 200", rec.Code)
		}
		var respDir DoctorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &respDir); err != nil {
			t.Fatalf("decode dir doctor: %v", err)
		}
		if respDir.OK || respDir.Checks[1].Passed {
			t.Fatalf("expected directory factoryctl to fail, got %+v", respDir)
		}
	})

	t.Run("supports injectable DoctorFn and never emits null checks", func(t *testing.T) {
		store, err := state.NewFileStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		srv, err := NewServer(ServerConfig{
			Auth:  AuthConfig{BearerToken: testBearerToken},
			Store: store,
			DoctorFn: func() DoctorResponse {
				return DoctorResponse{
					OK:      true,
					Checks:  nil,
					Runtime: DefaultDoctorRuntime(),
				}
			},
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		rec := doAPIRequest(srv.Handler(), http.MethodGet, "/api/v1/doctor", nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if strings.Contains(rec.Body.String(), `"checks":null`) {
			t.Fatalf("checks must never serialize as null: %s", rec.Body.String())
		}
	})
}

func TestGUIEndpoints_Projects(t *testing.T) {
	srv, store, stateDir := newFullGUITestServer(t, nil, nil, nil)
	h := srv.Handler()

	// Empty state dir -> {"projects":[]}, never null.
	rec := doAPIRequest(h, http.MethodGet, "/api/v1/projects", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty GET /api/v1/projects status = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"projects":null`) {
		t.Fatalf("projects must never serialize as null: %s", rec.Body.String())
	}
	var emptyResp ProjectListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyResp); err != nil {
		t.Fatalf("decode empty projects: %v", err)
	}
	if emptyResp.Projects == nil || len(emptyResp.Projects) != 0 {
		t.Fatalf("expected empty projects slice, got %#v", emptyResp.Projects)
	}

	// Create tasks across multiple projects out of order + stray invalid entries.
	for _, pid := range []state.ProjectID{"z-proj", "a-proj", "m-proj"} {
		if _, err := store.CreateTask(state.Task{ID: "t1", ProjectID: pid, Title: "Task"}, "seto"); err != nil {
			t.Fatalf("CreateTask %s: %v", pid, err)
		}
	}
	_ = os.MkdirAll(filepath.Join(stateDir, "projects", ".hidden"), 0o700)
	_ = os.WriteFile(filepath.Join(stateDir, "projects", "readme.txt"), []byte("x"), 0o600)

	rec = doAPIRequest(h, http.MethodGet, "/api/v1/projects", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("populated GET /api/v1/projects status = %d, want 200", rec.Code)
	}
	var resp ProjectListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode projects: %v", err)
	}
	want := []state.ProjectID{"a-proj", "m-proj", "z-proj"}
	if len(resp.Projects) != len(want) {
		t.Fatalf("projects = %v, want %v", resp.Projects, want)
	}
	for i := range want {
		if resp.Projects[i] != want[i] {
			t.Fatalf("projects[%d] = %q, want %q", i, resp.Projects[i], want[i])
		}
	}
}

func TestGUIEndpoints_CreateTask(t *testing.T) {
	srv, store, _ := newFullGUITestServer(t, nil, nil, nil)
	h := srv.Handler()

	// Happy path with positive budget_usd -> 201 + task_budget_configured audit event.
	body := []byte(`{"id":"GUI-1","title":"Build task dashboard","description":"Electron parity","budget_usd":12.5,"actor":"alice"}`)
	rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks", body, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST task status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var created CreateTaskResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created task: %v", err)
	}
	if created.ID != "GUI-1" || created.ProjectID != "fragua" || created.Title != "Build task dashboard" ||
		created.Description != "Electron parity" || created.ExecutionStatus != state.ExecutionQueued || created.BudgetUSD != 12.5 {
		t.Fatalf("unexpected created task: %+v", created)
	}

	events, err := store.ListEvents("fragua")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var foundBudgetEvent bool
	for _, ev := range events {
		if ev.Type == "task_budget_configured" && ev.TaskID == "GUI-1" && ev.Actor == "alice" {
			foundBudgetEvent = true
			if ev.Payload["budget_usd"] != 12.5 {
				t.Fatalf("unexpected budget payload: %+v", ev.Payload)
			}
		}
	}
	if !foundBudgetEvent {
		t.Fatalf("expected task_budget_configured audit event, got %+v", events)
	}

	// Duplicate task ID -> 409 Conflict.
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks", body, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate task status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}

	// Zero budget & omitted actor -> uses X-Fragua-Actor, no budget audit event.
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks", []byte(`{"id":"GUI-2","title":"Zero budget task"}`), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("zero-budget task status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	events, _ = store.ListEvents("fragua")
	for _, ev := range events {
		if ev.TaskID == "GUI-2" && ev.Type == "task_budget_configured" {
			t.Fatalf("unexpected task_budget_configured event for zero budget task")
		}
		if ev.TaskID == "GUI-2" && ev.Type == "task_created" && ev.Actor != "seto" {
			t.Fatalf("expected actor fallback to X-Fragua-Actor 'seto', got %q", ev.Actor)
		}
	}

	// Validation errors -> 400 Bad Request.
	badBodies := [][]byte{
		[]byte(`{"id":"","title":"Missing ID"}`),
		[]byte(`{"id":"../escape","title":"Traversal ID"}`),
		[]byte(`{"id":"GUI-3","title":"   "}`),
		[]byte(`{"id":"GUI-4","title":"Negative budget","budget_usd":-0.01}`),
	}
	for i, payload := range badBodies {
		rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks", payload, nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("bad create task payload[%d] status = %d, want 400; body=%s", i, rec.Code, rec.Body.String())
		}
	}
}

func TestGUIEndpoints_RecordPlan(t *testing.T) {
	srv, store, _ := newFullGUITestServer(t, nil, nil, nil)
	if _, err := store.CreateTask(state.Task{
		ID:        "GUI-PLAN",
		ProjectID: "fragua",
		Title:     "Plan recording via API",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	h := srv.Handler()

	// Record v1 with files -> exact deterministic SHA-256 matching cmd/fragua computePlanHash.
	planPayload := []byte(`{"summary":"  Implement local GUI endpoints  ","files":[" internal/api/server.go ","","cmd/fragua/commands.go"],"actor":"planner-ui"}`)
	rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/GUI-PLAN/plans", planPayload, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST plan v1 status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var resp RecordPlanResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode plan response: %v", err)
	}
	wantHash := state.ComputeSHA256([]byte("Implement local GUI endpoints\nfiles:\ninternal/api/server.go\ncmd/fragua/commands.go\n"))
	if resp.PlanVersion != 1 || resp.PlanHash != wantHash || resp.Summary != "Implement local GUI endpoints" || resp.CreatedAt.IsZero() {
		t.Fatalf("unexpected plan v1 response: %+v (wantHash=%s)", resp, wantHash)
	}
	if len(resp.Files) != 2 || resp.Files[0] != "internal/api/server.go" || resp.Files[1] != "cmd/fragua/commands.go" {
		t.Fatalf("unexpected sanitized files: %+v", resp.Files)
	}

	// Approve v1, then record v2 without files -> v2 hash matches summary-only SHA-256 and invalidates v1 approval!
	approveBody, _ := json.Marshal(PlanApprovalRequest{
		ActorType:   state.ActorHuman,
		PlanVersion: 1,
		PlanHash:    resp.PlanHash,
		Decision:    state.DecisionApproved,
	})
	if appRec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/GUI-PLAN/approvals/plan", approveBody, nil); appRec.Code != http.StatusCreated {
		t.Fatalf("approve v1 failed: %d %s", appRec.Code, appRec.Body.String())
	}

	rec2 := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/GUI-PLAN/plans", []byte(`{"summary":"Revise plan without files"}`), nil)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("POST plan v2 status = %d, want 201; body=%s", rec2.Code, rec2.Body.String())
	}
	var resp2 RecordPlanResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode plan v2: %v", err)
	}
	wantHash2 := state.ComputeSHA256([]byte("Revise plan without files"))
	if resp2.PlanVersion != 2 || resp2.PlanHash != wantHash2 {
		t.Fatalf("unexpected plan v2 response: %+v (wantHash=%s)", resp2, wantHash2)
	}
	if fetchApprovalStatus(t, h, "fragua", "GUI-PLAN").HasValidPlanApproval {
		t.Fatal("recording plan v2 must invalidate v1 approval")
	}

	// Empty summary -> 400; missing task -> 404.
	if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/GUI-PLAN/plans", []byte(`{"summary":"   "}`), nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty summary status = %d, want 400", rec.Code)
	}
	if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/does-not-exist/plans", []byte(`{"summary":"valid"}`), nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing task plan status = %d, want 404", rec.Code)
	}
}

func TestGUIEndpoints_StopTask(t *testing.T) {
	t.Run("nil StopController returns 503 Service Unavailable", func(t *testing.T) {
		srv, _ := newTestServer(t, nil)
		rec := doAPIRequest(srv.Handler(), http.MethodPost, "/api/v1/projects/fragua/tasks/t1/stop", []byte(`{"actor":"seto","reason":"halt"}`), nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("nil StopController status = %d, want 503; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("happy path persists stop latch, reports external_reverted false and uncertain ops", func(t *testing.T) {
		srv, store, _ := newFullGUITestServer(t, nil, nil, nil)
		if _, err := store.CreateTask(state.Task{ID: "t-run", ProjectID: "fragua", Title: "Running task"}, "seto"); err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		_, _ = store.TransitionExecution("fragua", "t-run", state.ExecutionPlanning, "plan", "orch")
		h1 := state.ComputeSHA256([]byte("plan"))
		_, _ = store.RecordPlan("fragua", "t-run", state.PlanRevision{Summary: "plan", ContentHash: h1}, "orch")
		_, _ = store.TransitionExecution("fragua", "t-run", state.ExecutionAwaitingPlanApproval, "await", "orch")
		_, _ = store.RecordApproval("fragua", "t-run", state.Approval{
			ID: "app-1", Scope: state.ApprovalScopePlan, Approver: "seto", ActorType: state.ActorHuman,
			PlanVersion: 1, PlanHash: h1, Decision: state.DecisionApproved,
		})
		_, _ = store.StartAttempt("fragua", "t-run", state.StartAttemptInput{AttemptID: "att-1", Actor: "worker"})
		_, _ = store.RecordUncertainOp("fragua", "t-run", "att-1", state.UncertainOperation{
			ID: "op-push", Kind: "git_push", Intent: "push branch", Outcome: state.OutcomeUnknown,
		}, "worker")

		h := srv.Handler()
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/t-run/stop", []byte(`{"actor":"seto","reason":"operator emergency halt"}`), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST stop status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"external_reverted":false`) {
			t.Fatalf("response must explicitly include external_reverted:false, got %s", rec.Body.String())
		}
		var rep control.StopReport
		if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
			t.Fatalf("decode stop report: %v", err)
		}
		if !rep.ConfirmedStopped || !rep.StopLatchPersisted || rep.ExternalReverted || rep.ExecutionStatus != state.ExecutionStopped {
			t.Fatalf("unexpected stop report: %+v", rep)
		}
		if len(rep.PotentiallyCompletedOps) != 1 || rep.PotentiallyCompletedOps[0].ID != "op-push" {
			t.Fatalf("expected potentially_completed_ops=[op-push], got %+v", rep.PotentiallyCompletedOps)
		}
		if rep.ExplicitFailure != "" {
			t.Fatalf("expected empty explicit_failure, got %q", rep.ExplicitFailure)
		}
	})

	t.Run("explicit sandbox stop failure surfaces StopReport with explicit_failure and external_reverted false", func(t *testing.T) {
		srv, store, _ := newFullGUITestServer(t, nil, nil, failingStopSandbox{stopErr: errors.New("vz vm stop timeout")})
		if _, err := store.CreateTask(state.Task{ID: "t-fail", ProjectID: "fragua", Title: "Failing stop"}, "seto"); err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		rec := doAPIRequest(srv.Handler(), http.MethodPost, "/api/v1/projects/fragua/tasks/t-fail/stop", []byte(`{"actor":"seto","reason":"halt"}`), nil)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("failing stop status = %d, want 500; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"external_reverted":false`) {
			t.Fatalf("failing stop response must explicitly include external_reverted:false, got %s", rec.Body.String())
		}
		var rep control.StopReport
		if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
			t.Fatalf("decode failing stop report: %v", err)
		}
		if rep.ConfirmedStopped || !rep.StopLatchPersisted || rep.ExternalReverted || !strings.Contains(rep.ExplicitFailure, "vz vm stop timeout") {
			t.Fatalf("unexpected failing stop report: %+v", rep)
		}
	})

	t.Run("validation, missing task, and completed task rejection", func(t *testing.T) {
		srv, store, _ := newFullGUITestServer(t, nil, nil, nil)
		if _, err := store.CreateTask(state.Task{ID: "t-done", ProjectID: "fragua", Title: "Done"}, "seto"); err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		_, _ = store.TransitionExecution("fragua", "t-done", state.ExecutionPlanning, "p", "o")
		h1 := state.ComputeSHA256([]byte("p"))
		_, _ = store.RecordPlan("fragua", "t-done", state.PlanRevision{Summary: "p", ContentHash: h1}, "o")
		_, _ = store.TransitionExecution("fragua", "t-done", state.ExecutionAwaitingPlanApproval, "a", "o")
		_, _ = store.RecordApproval("fragua", "t-done", state.Approval{
			ID: "a1", Scope: state.ApprovalScopePlan, Approver: "seto", ActorType: state.ActorHuman,
			PlanVersion: 1, PlanHash: h1, Decision: state.DecisionApproved,
		})
		_, _ = store.StartAttempt("fragua", "t-done", state.StartAttemptInput{AttemptID: "att-1", Actor: "w"})
		_, _ = store.TransitionExecution("fragua", "t-done", state.ExecutionCompleted, "done", "w")

		h := srv.Handler()
		// Missing reason -> 400.
		if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/t-done/stop", []byte(`{"actor":"seto","reason":"   "}`), nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("empty reason status = %d, want 400", rec.Code)
		}
		// Non-human actor_type -> 403.
		if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/t-done/stop", []byte(`{"actor":"bot","actor_type":"agent","reason":"halt"}`), nil); rec.Code != http.StatusForbidden {
			t.Fatalf("non-human stop status = %d, want 403", rec.Code)
		}
		// Nonexistent task -> 404.
		if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/missing/stop", []byte(`{"actor":"seto","reason":"halt"}`), nil); rec.Code != http.StatusNotFound {
			t.Fatalf("missing task stop status = %d, want 404", rec.Code)
		}
		// Completed task -> 409 Conflict.
		if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/t-done/stop", []byte(`{"actor":"seto","reason":"halt"}`), nil); rec.Code != http.StatusConflict {
			t.Fatalf("completed task stop status = %d, want 409; body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestGUIEndpoints_ReconcileProject(t *testing.T) {
	t.Run("nil Reconciler returns 503 Service Unavailable", func(t *testing.T) {
		srv, _ := newTestServer(t, nil)
		rec := doAPIRequest(srv.Handler(), http.MethodPost, "/api/v1/projects/fragua/reconcile", []byte(`{}`), nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("nil Reconciler status = %d, want 503; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("reconciles empty and populated project with default and explicit threshold", func(t *testing.T) {
		baseTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		now := baseTime
		clock := func() time.Time { return now }

		srv, store, _ := newFullGUITestServer(t, clock, nil, nil)
		h := srv.Handler()

		// Empty project with empty body -> 200 OK, non-null outcomes=[], host_availability_note present.
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/empty-proj/reconcile", nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("empty reconcile status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), `"outcomes":null`) {
			t.Fatalf("outcomes must never be null: %s", rec.Body.String())
		}
		var emptyOut ReconcileResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &emptyOut); err != nil {
			t.Fatalf("decode empty reconcile: %v", err)
		}
		if emptyOut.ProjectID != "empty-proj" || emptyOut.HostAvailabilityNote != recovery.LocalHostAvailabilityNote || len(emptyOut.Outcomes) != 0 {
			t.Fatalf("unexpected empty reconcile response: %+v", emptyOut)
		}

		// Create queued task + expired-lease running task.
		_, _ = store.CreateTask(state.Task{ID: "t-q", ProjectID: "fragua", Title: "Queued"}, "seto")
		_, _ = store.CreateTask(state.Task{ID: "t-r", ProjectID: "fragua", Title: "Resume"}, "seto")
		_, _ = store.TransitionExecution("fragua", "t-r", state.ExecutionPlanning, "p", "o")
		h1 := state.ComputeSHA256([]byte("p"))
		_, _ = store.RecordPlan("fragua", "t-r", state.PlanRevision{Summary: "p", ContentHash: h1}, "o")
		_, _ = store.TransitionExecution("fragua", "t-r", state.ExecutionAwaitingPlanApproval, "a", "o")
		_, _ = store.RecordApproval("fragua", "t-r", state.Approval{
			ID: "a1", Scope: state.ApprovalScopePlan, Approver: "seto", ActorType: state.ActorHuman,
			PlanVersion: 1, PlanHash: h1, Decision: state.DecisionApproved,
		})
		_, _ = store.AcquireLease("fragua", "t-r", "worker-1", 1*time.Minute)
		_, _ = store.StartAttempt("fragua", "t-r", state.StartAttemptInput{AttemptID: "att-1", Actor: "worker-1"})

		now = baseTime.Add(10 * time.Minute)
		rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/reconcile", []byte(`{"stale_threshold_seconds":120}`), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("populated reconcile status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		var out ReconcileResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode reconcile: %v", err)
		}
		if out.ProjectID != "fragua" || out.HostAvailabilityNote != recovery.LocalHostAvailabilityNote || len(out.Outcomes) != 2 {
			t.Fatalf("unexpected reconcile response: %+v", out)
		}
		actions := map[state.TaskID]recovery.ReconcileAction{}
		for _, o := range out.Outcomes {
			actions[o.TaskID] = o.Action
			if o.HostAvailabilityNote == "" {
				t.Errorf("outcome %s missing host_availability_note", o.TaskID)
			}
		}
		if actions["t-q"] != recovery.ActionNoop || actions["t-r"] != recovery.ActionSafeResume {
			t.Fatalf("unexpected reconcile actions: %+v", actions)
		}

		// Invalid stale_threshold_seconds (<= 0) -> 400 Bad Request.
		for _, bad := range [][]byte{
			[]byte(`{"stale_threshold_seconds":0}`),
			[]byte(`{"stale_threshold_seconds":-30}`),
		} {
			if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/reconcile", bad, nil); rec.Code != http.StatusBadRequest {
				t.Errorf("bad threshold %s status = %d, want 400", string(bad), rec.Code)
			}
		}
	})
}

func TestGUIEndpoints_TelemetryReport(t *testing.T) {
	fixedTime := time.Date(2026, 12, 19, 15, 30, 0, 0, time.UTC)
	clock := func() time.Time { return fixedTime }

	t.Run("nil telemetry collector returns valid zero-spend partial-data report", func(t *testing.T) {
		srv, _, _ := newFullGUITestServer(t, clock, nil, nil)
		rec := doAPIRequest(srv.Handler(), http.MethodGet, "/api/v1/telemetry/report", nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET telemetry report (nil) status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		var rep telemetry.EconomyReport
		if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
			t.Fatalf("decode report: %v", err)
		}
		if !rep.GeneratedAt.Equal(fixedTime) {
			t.Fatalf("generated_at = %s, want %s", rep.GeneratedAt, fixedTime)
		}
		if rep.TotalTasks != 0 || rep.TotalDirectCostUSD != 0 || !rep.PartialData || len(rep.Disclosures) == 0 {
			t.Fatalf("unexpected zero-spend report: %+v", rep)
		}
	})

	t.Run("populated telemetry collector returns accurate SMA-158 evaluation report", func(t *testing.T) {
		col := telemetry.NewCollector()
		if err := col.UpsertTask(telemetry.TaskRecord{
			TaskID:               "SMA-178",
			Category:             telemetry.CategoryFeature,
			Attempts:             2,
			FailedAttempts:       1,
			Accepted:             true,
			CorrectionRounds:     1,
			InputTokens:          2500,
			OutputTokens:         800,
			ModelCalls:           2,
			FailedModelCalls:     1,
			BaselineHumanMinutes: 60,
			BaselineSource:       telemetry.BaselineMeasured,
			Costs: telemetry.CostBreakdown{
				VariableModelUSD:   model.CostUSD(0.75),
				VariableCIInfraUSD: model.CostUSD(0.10),
				HumanActiveMinutes: 15,
				HumanReviewMinutes: 10,
			},
		}); err != nil {
			t.Fatalf("UpsertTask: %v", err)
		}

		srv, _, _ := newFullGUITestServer(t, clock, col, nil)
		rec := doAPIRequest(srv.Handler(), http.MethodGet, "/api/v1/telemetry/report", nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET telemetry report status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		var rep telemetry.EconomyReport
		if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
			t.Fatalf("decode report: %v", err)
		}
		if rep.TotalTasks != 1 || rep.AcceptedTasks != 1 || rep.FailedAttempts != 1 || rep.VariableModelUSD != model.CostUSD(0.75) {
			t.Fatalf("unexpected populated report: %+v", rep)
		}
	})
}

func TestGUIEndpoints_TaskDetailLeaseSummaryNeverLeaksToken(t *testing.T) {
	srv, store, _ := newFullGUITestServer(t, nil, nil, nil)
	if _, err := store.CreateTask(state.Task{
		ID:        "lease-task",
		ProjectID: "fragua",
		Title:     "Lease secret protection",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	h := srv.Handler()

	// Without lease -> lease_active=false, lease omitted.
	rec := doAPIRequest(h, http.MethodGet, "/api/v1/projects/fragua/tasks/lease-task", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET task without lease status = %d, want 200", rec.Code)
	}
	var noLease TaskDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &noLease); err != nil {
		t.Fatalf("decode task detail: %v", err)
	}
	if noLease.LeaseActive || noLease.Lease != nil {
		t.Fatalf("expected no lease info, got active=%v lease=%+v", noLease.LeaseActive, noLease.Lease)
	}

	// Acquire lease -> detail exposes safe lease summary WITHOUT Lease.Token.
	lease, err := store.AcquireLease("fragua", "lease-task", "worker-alpha", 5*time.Minute)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	rec = doAPIRequest(h, http.MethodGet, "/api/v1/projects/fragua/tasks/lease-task", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET task with lease status = %d, want 200", rec.Code)
	}
	raw := rec.Body.String()
	if strings.Contains(raw, lease.Token) {
		t.Fatalf("task detail response leaked secret Lease.Token!")
	}
	if strings.Contains(strings.ToLower(raw), `"token"`) {
		t.Fatalf("task detail response must not expose any token field: %s", raw)
	}
	var withLease TaskDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &withLease); err != nil {
		t.Fatalf("decode task detail with lease: %v", err)
	}
	if !withLease.LeaseActive || withLease.Lease == nil || withLease.Lease.Owner != "worker-alpha" || !withLease.Lease.Active {
		t.Fatalf("unexpected safe lease summary: active=%v lease=%+v", withLease.LeaseActive, withLease.Lease)
	}
}

func TestGUIEndpoints_FullLifecycleViaHTTP(t *testing.T) {
	srv, _, _ := newFullGUITestServer(t, nil, nil, nil)
	h := srv.Handler()

	// 1. Doctor
	if rec := doAPIRequest(h, http.MethodGet, "/api/v1/doctor", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("doctor status = %d", rec.Code)
	}
	// 2. Create task
	if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/gui-e2e/tasks", []byte(`{"id":"T-1","title":"Full GUI flow","budget_usd":5}`), nil); rec.Code != http.StatusCreated {
		t.Fatalf("create task status = %d; body=%s", rec.Code, rec.Body.String())
	}
	// 3. List projects
	rec := doAPIRequest(h, http.MethodGet, "/api/v1/projects", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"gui-e2e"`) {
		t.Fatalf("list projects = %d %s", rec.Code, rec.Body.String())
	}
	// 4. Record plan
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/gui-e2e/tasks/T-1/plans", []byte(`{"summary":"Ship GUI parity","files":["internal/api/server.go"]}`), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("record plan status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var planResp RecordPlanResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &planResp)

	// 5. Approve plan
	appBody, _ := json.Marshal(PlanApprovalRequest{
		ActorType:   state.ActorHuman,
		PlanVersion: planResp.PlanVersion,
		PlanHash:    planResp.PlanHash,
		Decision:    state.DecisionApproved,
		Reason:      "LGTM",
	})
	if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/gui-e2e/tasks/T-1/approvals/plan", appBody, nil); rec.Code != http.StatusCreated {
		t.Fatalf("approve plan status = %d; body=%s", rec.Code, rec.Body.String())
	}
	// 6. Reconcile project
	if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/gui-e2e/reconcile", []byte(`{}`), nil); rec.Code != http.StatusOK {
		t.Fatalf("reconcile status = %d; body=%s", rec.Code, rec.Body.String())
	}
	// 7. Stop task
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/gui-e2e/tasks/T-1/stop", []byte(`{"actor":"seto","reason":"done testing"}`), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"external_reverted":false`) {
		t.Fatalf("stop status = %d; body=%s", rec.Code, rec.Body.String())
	}
	// 8. Telemetry report
	if rec := doAPIRequest(h, http.MethodGet, "/api/v1/telemetry/report", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("telemetry report status = %d; body=%s", rec.Code, rec.Body.String())
	}
}

func TestGUIEndpoints_EdgeCases(t *testing.T) {
	srv, store, _ := newFullGUITestServer(t, nil, nil, nil)
	if _, err := store.CreateTask(state.Task{ID: "t1", ProjectID: "fragua", Title: "Edge"}, "seto"); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	h := srv.Handler()

	// Invalid project / task IDs return 400.
	invalidPaths := []string{
		"/api/v1/projects/-bad/tasks",
		"/api/v1/projects/-bad/reconcile",
		"/api/v1/projects/fragua/tasks/-bad/plans",
		"/api/v1/projects/fragua/tasks/-bad/stop",
	}
	for _, p := range invalidPaths {
		if rec := doAPIRequest(h, http.MethodPost, p, []byte(`{}`), nil); rec.Code != http.StatusBadRequest {
			t.Errorf("invalid path POST %s: status = %d, want 400", p, rec.Code)
		}
	}

	// Trailing JSON on optional reconcile body -> 400.
	if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/reconcile", []byte(`{"stale_threshold_seconds":60}{"extra":1}`), nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing reconcile JSON status = %d, want 400", rec.Code)
	}

	// Plan with whitespace-only files array treats files as empty.
	rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/t1/plans", []byte(`{"summary":"Only summary","files":["  ",""]}`), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("plan whitespace files status = %d, want 201", rec.Code)
	}
	var planResp RecordPlanResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &planResp); err != nil {
		t.Fatalf("decode plan: %v", err)
	}
	if planResp.PlanHash != state.ComputeSHA256([]byte("Only summary")) || len(planResp.Files) != 0 {
		t.Fatalf("expected summary-only hash and empty files, got %+v", planResp)
	}

	// Missing factoryctl path fails stat cleanly in doctor.
	tmp := t.TempDir()
	srvMissing, err := NewServer(ServerConfig{
		Auth:           AuthConfig{BearerToken: testBearerToken},
		Store:          store,
		ManifestPath:   filepath.Join(tmp, "missing.yaml"),
		FactoryCtlPath: filepath.Join(tmp, "missing-factoryctl"),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	docRec := doAPIRequest(srvMissing.Handler(), http.MethodGet, "/api/v1/doctor", nil, nil)
	if docRec.Code != http.StatusOK {
		t.Fatalf("missing factoryctl doctor status = %d, want 200", docRec.Code)
	}
	var docResp DoctorResponse
	if err := json.Unmarshal(docRec.Body.Bytes(), &docResp); err != nil || docResp.OK || docResp.Checks[1].Passed {
		t.Fatalf("expected failing factoryctl stat check, got %+v (err=%v)", docResp, err)
	}
}
