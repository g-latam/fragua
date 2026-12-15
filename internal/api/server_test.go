package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
)

func newTestServer(t *testing.T, collector *telemetry.Collector) (*Server, *state.FileStore) {
	t.Helper()
	store, err := state.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}
	srv, err := NewServer(ServerConfig{
		Addr:      "127.0.0.1:8080",
		Auth:      AuthConfig{BearerToken: testBearerToken},
		Store:     store,
		Telemetry: collector,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	return srv, store
}

func doAPIRequest(handler http.Handler, method, path string, body []byte, mutate func(*http.Request)) *httptest.ResponseRecorder {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, rdr)
	req.Header.Set("Authorization", "Bearer "+testBearerToken)
	if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch || method == http.MethodDelete {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ActorHeader, "seto")
	}
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestNewServerAndHTTPServerValidation(t *testing.T) {
	store, err := state.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	if _, err := NewServer(ServerConfig{Auth: AuthConfig{BearerToken: "short"}, Store: store}); !errors.Is(err, ErrInvalidAuthConfig) {
		t.Fatalf("weak auth err = %v, want ErrInvalidAuthConfig", err)
	}
	if _, err := NewServer(ServerConfig{Auth: AuthConfig{BearerToken: testBearerToken}, Store: nil}); err == nil {
		t.Fatal("nil store should fail")
	}
	if _, err := NewServer(ServerConfig{Addr: "0.0.0.0:8080", Auth: AuthConfig{BearerToken: testBearerToken}, Store: store}); !errors.Is(err, ErrNonLoopbackAddress) {
		t.Fatalf("non-loopback Addr err = %v, want ErrNonLoopbackAddress", err)
	}

	srv, err := NewServer(ServerConfig{Auth: AuthConfig{BearerToken: testBearerToken}, Store: store})
	if err != nil {
		t.Fatalf("NewServer without Addr failed: %v", err)
	}
	if _, err := srv.HTTPServer(":8080"); !errors.Is(err, ErrNonLoopbackAddress) {
		t.Fatalf("HTTPServer(:8080) err = %v, want ErrNonLoopbackAddress", err)
	}
	if _, err := srv.HTTPServer("0.0.0.0:8080"); !errors.Is(err, ErrNonLoopbackAddress) {
		t.Fatalf("HTTPServer(0.0.0.0:8080) err = %v, want ErrNonLoopbackAddress", err)
	}
	httpSrv, err := srv.HTTPServer("127.0.0.1:8080")
	if err != nil {
		t.Fatalf("HTTPServer(127.0.0.1:8080) failed: %v", err)
	}
	if httpSrv.Addr != "127.0.0.1:8080" || httpSrv.Handler == nil || httpSrv.ReadHeaderTimeout <= 0 {
		t.Fatalf("unexpected http.Server config: %+v", httpSrv)
	}
}

func TestServer_SecurityDefensesEndToEnd(t *testing.T) {
	srv, store := newTestServer(t, nil)
	if _, err := store.CreateTask(state.Task{
		ID:        "SMA-170",
		ProjectID: "fragua",
		Title:     "Local API approvals",
		DiffSHA:   "diff-1",
		HeadSHA:   "head-1",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	h := srv.Handler()

	// Anonymous local request -> 401 Unauthorized (both read and write and healthz).
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/api/v1/projects/fragua/tasks"},
		{http.MethodGet, "/api/v1/projects/fragua/tasks/SMA-170"},
		{http.MethodGet, "/api/v1/projects/fragua/events"},
		{http.MethodGet, "/api/v1/projects/fragua/tasks/SMA-170/approval-status"},
		{http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/plan"},
	} {
		rec := doAPIRequest(h, tc.method, tc.path, []byte(`{}`), func(r *http.Request) {
			r.Header.Del("Authorization")
		})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("anonymous %s %s: status = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	// Wrong bearer token -> 401 Unauthorized.
	rec := doAPIRequest(h, http.MethodGet, "/api/v1/projects/fragua/tasks", nil, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer wrong-token-0123456789abcdef012345")
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", rec.Code)
	}

	// DNS rebinding Host: evil.example -> 403 Forbidden.
	rec = doAPIRequest(h, http.MethodGet, "/api/v1/projects/fragua/tasks", nil, func(r *http.Request) {
		r.Host = "evil.example"
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("DNS rebinding Host status = %d, want 403", rec.Code)
	}

	// Cross-origin Origin: https://evil.example -> 403 Forbidden.
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", []byte(`{}`), func(r *http.Request) {
		r.Header.Set("Origin", "https://evil.example")
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin Origin status = %d, want 403", rec.Code)
	}

	// Sec-Fetch-Site: cross-site -> 403 Forbidden.
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", []byte(`{}`), func(r *http.Request) {
		r.Header.Set("Sec-Fetch-Site", "cross-site")
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("Sec-Fetch-Site cross-site status = %d, want 403", rec.Code)
	}

	// Unknown JSON field rejected (DisallowUnknownFields) -> 400 Bad Request.
	unknownFieldBody := []byte(`{"actor_type":"human","diff_sha":"diff-1","head_sha":"head-1","decision":"approved","extra_field":true}`)
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", unknownFieldBody, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown JSON field status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}

	// Trailing JSON tokens rejected -> 400 Bad Request.
	trailingBody := []byte(`{"actor_type":"human","diff_sha":"diff-1","head_sha":"head-1","decision":"approved"}{"extra":1}`)
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", trailingBody, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}

	// Oversized request body (> 64 KiB) rejected -> 413 Request Entity Too Large.
	oversized := []byte(`{"actor_type":"human","diff_sha":"diff-1","head_sha":"head-1","decision":"approved","reason":"` + strings.Repeat("x", int(DefaultMaxBodyBytes)+1024) + `"}`)
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", oversized, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413; body=%s", rec.Code, rec.Body.String())
	}
}

func TestServer_ProjectIsolationAndTaskInspection(t *testing.T) {
	col := telemetry.NewCollector()
	if err := col.UpsertTask(telemetry.TaskRecord{
		TaskID:         "SMA-170",
		Category:       telemetry.CategoryFeature,
		BaselineSource: telemetry.BaselineMeasured,
	}); err != nil {
		t.Fatalf("UpsertTask failed: %v", err)
	}
	srv, store := newTestServer(t, col)

	if _, err := store.CreateTask(state.Task{
		ID:        "SMA-170",
		ProjectID: "proj-a",
		Title:     "Project A task",
		DiffSHA:   "diff-a1",
		HeadSHA:   "head-a1",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask proj-a failed: %v", err)
	}
	if _, err := store.CreateTask(state.Task{
		ID:        "SMA-999",
		ProjectID: "proj-b",
		Title:     "Project B secret task",
	}, "bob"); err != nil {
		t.Fatalf("CreateTask proj-b failed: %v", err)
	}
	if _, err := store.UpdateCIStatus("proj-a", "SMA-170", state.CIPassed, "ci"); err != nil {
		t.Fatalf("UpdateCIStatus failed: %v", err)
	}
	if _, err := store.UpdateAcceptanceStatus("proj-a", "SMA-170", state.AcceptanceAccepted, "seto"); err != nil {
		t.Fatalf("UpdateAcceptanceStatus failed: %v", err)
	}

	h := srv.Handler()

	// List tasks for proj-a returns ONLY proj-a tasks.
	rec := doAPIRequest(h, http.MethodGet, "/api/v1/projects/proj-a/tasks", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list tasks status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var listResp TaskListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if listResp.ProjectID != "proj-a" || len(listResp.Tasks) != 1 || listResp.Tasks[0].ID != "SMA-170" {
		t.Fatalf("unexpected proj-a list: %+v", listResp)
	}

	// Cross-project task detail lookup returns 404.
	rec = doAPIRequest(h, http.MethodGet, "/api/v1/projects/proj-a/tasks/SMA-999", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-project task status = %d, want 404", rec.Code)
	}

	// Invalid project ID returns 400.
	rec = doAPIRequest(h, http.MethodGet, "/api/v1/projects/-bad/tasks", nil, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid project ID status = %d, want 400", rec.Code)
	}

	// Task detail includes statuses, SHAs, and optional telemetry.
	rec = doAPIRequest(h, http.MethodGet, "/api/v1/projects/proj-a/tasks/SMA-170", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("task detail status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var detail TaskDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail response: %v", err)
	}
	if detail.ID != "SMA-170" || detail.CIStatus != state.CIPassed || detail.AcceptanceStatus != state.AcceptanceAccepted {
		t.Fatalf("unexpected task detail: %+v", detail)
	}
	if detail.DiffSHA != "diff-a1" || detail.HeadSHA != "head-a1" {
		t.Fatalf("unexpected task SHAs: diff=%q head=%q", detail.DiffSHA, detail.HeadSHA)
	}
	if detail.Telemetry == nil || detail.Telemetry.TaskID != "SMA-170" {
		t.Fatalf("expected optional telemetry record attached, got %+v", detail.Telemetry)
	}

	// Events endpoint is strictly scoped to proj-a.
	rec = doAPIRequest(h, http.MethodGet, "/api/v1/projects/proj-a/events", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list events status = %d, want 200", rec.Code)
	}
	var evResp EventListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &evResp); err != nil {
		t.Fatalf("decode events response: %v", err)
	}
	if evResp.ProjectID != "proj-a" || len(evResp.Events) == 0 {
		t.Fatalf("unexpected events response: %+v", evResp)
	}
	for _, ev := range evResp.Events {
		if ev.ProjectID != "proj-a" {
			t.Fatalf("cross-project event leaked: %+v", ev)
		}
	}
}

func TestServer_SelfApprovalBlockedAndAudited(t *testing.T) {
	srv, store := newTestServer(t, nil)
	if _, err := store.CreateTask(state.Task{
		ID:        "SMA-170",
		ProjectID: "fragua",
		Title:     "Anti self approval",
		DiffSHA:   "diff-1",
		HeadSHA:   "head-1",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	h1 := state.ComputeSHA256([]byte("plan v1"))
	if _, err := store.RecordPlan("fragua", "SMA-170", state.PlanRevision{
		Summary:     "plan v1",
		ContentHash: h1,
	}, "planner"); err != nil {
		t.Fatalf("RecordPlan failed: %v", err)
	}

	h := srv.Handler()
	nonHumanTypes := []state.ActorType{state.ActorModel, state.ActorAgent, state.ActorSystem, ""}

	for _, actorType := range nonHumanTypes {
		planBody, _ := json.Marshal(PlanApprovalRequest{
			Approver:    "gpt-5",
			ActorType:   actorType,
			PlanVersion: 1,
			PlanHash:    h1,
			Decision:    state.DecisionApproved,
			Reason:      "self-approve plan",
		})
		rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/plan", planBody, nil)
		if rec.Code != http.StatusForbidden {
			t.Errorf("plan self-approval actor_type=%q: status = %d, want 403; body=%s", actorType, rec.Code, rec.Body.String())
		}

		pubBody, _ := json.Marshal(PublishApprovalRequest{
			Approver:  "worker-agent",
			ActorType: actorType,
			DiffSHA:   "diff-1",
			HeadSHA:   "head-1",
			Decision:  state.DecisionApproved,
			Reason:    "self-approve publish",
		})
		rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", pubBody, nil)
		if rec.Code != http.StatusForbidden {
			t.Errorf("publish self-approval actor_type=%q: status = %d, want 403; body=%s", actorType, rec.Code, rec.Body.String())
		}
	}

	// Verify zero valid approvals exist AND every rejected attempt was durably audited.
	rec := doAPIRequest(h, http.MethodGet, "/api/v1/projects/fragua/tasks/SMA-170/approval-status", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("approval-status status = %d, want 200", rec.Code)
	}
	var status ApprovalStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode approval-status: %v", err)
	}
	if status.HasValidPlanApproval || status.HasValidPublishApproval {
		t.Fatalf("non-human actor gained approval: %+v", status)
	}

	evRec := doAPIRequest(h, http.MethodGet, "/api/v1/projects/fragua/events", nil, nil)
	if evRec.Code != http.StatusOK {
		t.Fatalf("events status = %d, want 200", evRec.Code)
	}
	var evResp EventListResponse
	if err := json.Unmarshal(evRec.Body.Bytes(), &evResp); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	rejectedCount := 0
	for _, ev := range evResp.Events {
		if ev.Type == "approval_rejected_non_human" {
			rejectedCount++
		}
	}
	wantRejected := len(nonHumanTypes) * 2
	if rejectedCount != wantRejected {
		t.Fatalf("audited approval_rejected_non_human count = %d, want %d", rejectedCount, wantRejected)
	}
}

func TestServer_PlanApprovalLifecycleInvalidationAndRejection(t *testing.T) {
	srv, store := newTestServer(t, nil)
	if _, err := store.CreateTask(state.Task{
		ID:        "SMA-170",
		ProjectID: "fragua",
		Title:     "Plan approval binding",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	if _, err := store.TransitionExecution("fragua", "SMA-170", state.ExecutionPlanning, "plan", "orch"); err != nil {
		t.Fatalf("TransitionExecution planning failed: %v", err)
	}
	h1 := state.ComputeSHA256([]byte("plan v1"))
	if _, err := store.RecordPlan("fragua", "SMA-170", state.PlanRevision{Summary: "plan v1", ContentHash: h1}, "planner"); err != nil {
		t.Fatalf("RecordPlan v1 failed: %v", err)
	}
	if _, err := store.TransitionExecution("fragua", "SMA-170", state.ExecutionAwaitingPlanApproval, "await", "orch"); err != nil {
		t.Fatalf("TransitionExecution awaiting failed: %v", err)
	}

	h := srv.Handler()

	// 1. Human approves plan v1 -> 201 Created.
	body, _ := json.Marshal(PlanApprovalRequest{
		Approver:    "seto",
		ActorType:   state.ActorHuman,
		PlanVersion: 1,
		PlanHash:    h1,
		Decision:    state.DecisionApproved,
		Reason:      "v1 looks good",
	})
	rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/plan", body, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("approve plan v1 status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}

	status := fetchApprovalStatus(t, h, "fragua", "SMA-170")
	if !status.HasValidPlanApproval || status.CurrentPlanVersion != 1 {
		t.Fatalf("status after v1 approval = %+v, want valid v1", status)
	}

	// 2. Plan mutated to v2 -> previous approval immediately invalidated.
	h2 := state.ComputeSHA256([]byte("plan v2 mutated"))
	if _, err := store.RecordPlan("fragua", "SMA-170", state.PlanRevision{Summary: "plan v2 mutated", ContentHash: h2}, "planner"); err != nil {
		t.Fatalf("RecordPlan v2 failed: %v", err)
	}

	status = fetchApprovalStatus(t, h, "fragua", "SMA-170")
	if status.HasValidPlanApproval || status.CurrentPlanVersion != 2 {
		t.Fatalf("status after plan v2 mutation = %+v, want invalid v2", status)
	}

	// 3. Stale v1 approval POST returns 409 Conflict.
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/plan", body, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale plan v1 POST status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}

	// 4. Wrong plan_hash for v2 returns 409 Conflict.
	badHashBody, _ := json.Marshal(PlanApprovalRequest{
		Approver:    "seto",
		ActorType:   state.ActorHuman,
		PlanVersion: 2,
		PlanHash:    h1,
		Decision:    state.DecisionApproved,
	})
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/plan", badHashBody, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("mismatched plan_hash POST status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}

	// 5. Approve v2, then explicitly reject v2 -> blocks execution!
	approveV2, _ := json.Marshal(PlanApprovalRequest{
		Approver:    "seto",
		ActorType:   state.ActorHuman,
		PlanVersion: 2,
		PlanHash:    h2,
		Decision:    state.DecisionApproved,
	})
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/plan", approveV2, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("approve v2 status = %d, want 201", rec.Code)
	}
	if !fetchApprovalStatus(t, h, "fragua", "SMA-170").HasValidPlanApproval {
		t.Fatal("expected v2 approval to be valid before explicit rejection")
	}

	rejectV2, _ := json.Marshal(PlanApprovalRequest{
		Approver:    "seto",
		ActorType:   state.ActorHuman,
		PlanVersion: 2,
		PlanHash:    h2,
		Decision:    state.DecisionRejected,
		Reason:      "found scope creep",
	})
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/plan", rejectV2, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("reject v2 status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	if fetchApprovalStatus(t, h, "fragua", "SMA-170").HasValidPlanApproval {
		t.Fatal("explicit rejection must invalidate plan approval")
	}
	if _, err := store.StartAttempt("fragua", "SMA-170", state.StartAttemptInput{AttemptID: "att-1", Actor: "worker"}); !errors.Is(err, state.ErrApprovalRequired) {
		t.Fatalf("StartAttempt after explicit rejection err = %v, want ErrApprovalRequired", err)
	}
}

func TestServer_PublishApprovalLifecycleSHABindingAndRejection(t *testing.T) {
	srv, store := newTestServer(t, nil)
	if _, err := store.CreateTask(state.Task{
		ID:        "SMA-170",
		ProjectID: "fragua",
		Title:     "Publish SHA binding",
		BaseSHA:   "base-1",
		DiffSHA:   "diff-sha-1",
		HeadSHA:   "head-sha-1",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}

	h := srv.Handler()

	// 1. Approve publish for SHA-1 -> 201 Created.
	pub1, _ := json.Marshal(PublishApprovalRequest{
		Approver:  "seto",
		ActorType: state.ActorHuman,
		DiffSHA:   "diff-sha-1",
		HeadSHA:   "head-sha-1",
		Decision:  state.DecisionApproved,
		Reason:    "diff reviewed",
	})
	rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", pub1, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("approve publish SHA-1 status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}

	status := fetchApprovalStatus(t, h, "fragua", "SMA-170")
	if !status.HasValidPublishApproval || status.DiffSHA != "diff-sha-1" || status.HeadSHA != "head-sha-1" {
		t.Fatalf("status after publish SHA-1 approval = %+v", status)
	}

	// 2. Update SHAs to SHA-2 -> old approval invalidated immediately.
	if _, err := store.UpdateTaskSHAs("fragua", "SMA-170", "", "diff-sha-2", "head-sha-2", "worker"); err != nil {
		t.Fatalf("UpdateTaskSHAs failed: %v", err)
	}

	status = fetchApprovalStatus(t, h, "fragua", "SMA-170")
	if status.HasValidPublishApproval || status.DiffSHA != "diff-sha-2" || status.HeadSHA != "head-sha-2" {
		t.Fatalf("status after SHA-2 update = %+v, want invalidated", status)
	}

	// 3. Stale SHA-1 publish approval POST returns 409 Conflict.
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", pub1, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale SHA-1 publish POST status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}

	// 4. Partially stale (new diff_sha, stale head_sha) returns 409 Conflict.
	partialStale, _ := json.Marshal(PublishApprovalRequest{
		Approver:  "seto",
		ActorType: state.ActorHuman,
		DiffSHA:   "diff-sha-2",
		HeadSHA:   "head-sha-1",
		Decision:  state.DecisionApproved,
	})
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", partialStale, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("partially stale publish POST status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}

	// 5. Approve SHA-2, then explicitly reject SHA-2 -> blocks publish.
	pub2, _ := json.Marshal(PublishApprovalRequest{
		Approver:  "seto",
		ActorType: state.ActorHuman,
		DiffSHA:   "diff-sha-2",
		HeadSHA:   "head-sha-2",
		Decision:  state.DecisionApproved,
	})
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", pub2, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("approve publish SHA-2 status = %d, want 201", rec.Code)
	}
	if !fetchApprovalStatus(t, h, "fragua", "SMA-170").HasValidPublishApproval {
		t.Fatal("expected SHA-2 publish approval to be valid")
	}

	rejectPub2, _ := json.Marshal(PublishApprovalRequest{
		Approver:  "seto",
		ActorType: state.ActorHuman,
		DiffSHA:   "diff-sha-2",
		HeadSHA:   "head-sha-2",
		Decision:  state.DecisionRejected,
		Reason:    "hold PR publication",
	})
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", rejectPub2, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("reject publish SHA-2 status = %d, want 201", rec.Code)
	}
	if fetchApprovalStatus(t, h, "fragua", "SMA-170").HasValidPublishApproval {
		t.Fatal("explicit publish rejection must invalidate publish approval")
	}
}

func TestServer_InMemoryPipeRoundTripNoNetworkPort(t *testing.T) {
	srv, store := newTestServer(t, nil)
	if _, err := store.CreateTask(state.Task{
		ID:        "SMA-170",
		ProjectID: "fragua",
		Title:     "Pipe transport verification",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}

	httpSrv, err := srv.HTTPServer("127.0.0.1:8080")
	if err != nil {
		t.Fatalf("HTTPServer failed: %v", err)
	}

	ln := newPipeListener()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- httpSrv.Serve(ln)
	}()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
		_ = ln.Close()
		<-serveDone
	}()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return ln.Dial()
			},
		},
	}

	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/projects/fragua/tasks", nil)
	if err != nil {
		t.Fatalf("NewRequest failed: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testBearerToken)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("in-memory HTTP roundtrip failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var listResp TaskListResponse
	if err := json.NewDecoder(resp.Body).Decode(&listResp); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if len(listResp.Tasks) != 1 || listResp.Tasks[0].ID != "SMA-170" {
		t.Fatalf("unexpected tasks over net.Pipe: %+v", listResp)
	}
}

func TestServer_EdgeCasesAndInputValidation(t *testing.T) {
	srv, store := newTestServer(t, nil)
	if _, err := store.CreateTask(state.Task{
		ID:        "SMA-170",
		ProjectID: "fragua",
		Title:     "Validation edge cases",
		DiffSHA:   "diff-1",
		HeadSHA:   "head-1",
	}, "seto"); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	h1 := state.ComputeSHA256([]byte("plan v1"))
	if _, err := store.RecordPlan("fragua", "SMA-170", state.PlanRevision{Summary: "plan v1", ContentHash: h1}, "planner"); err != nil {
		t.Fatalf("RecordPlan failed: %v", err)
	}
	h := srv.Handler()

	// Authenticated /healthz returns 200 OK.
	if rec := doAPIRequest(h, http.MethodGet, "/healthz", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", rec.Code)
	}

	// Non-human X-Fragua-Actor-Type header blocked with 403.
	rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/plan", []byte(`{}`), func(r *http.Request) {
		r.Header.Set(ActorTypeHeader, "model")
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("X-Fragua-Actor-Type=model status = %d, want 403", rec.Code)
	}

	// Invalid task ID returns 400.
	if rec := doAPIRequest(h, http.MethodGet, "/api/v1/projects/fragua/tasks/-bad", nil, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid task ID status = %d, want 400", rec.Code)
	}
	if rec := doAPIRequest(h, http.MethodGet, "/api/v1/projects/fragua/tasks/missing/approval-status", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing task approval-status = %d, want 404", rec.Code)
	}

	// Invalid plan approval fields -> 400.
	badPlanPayloads := [][]byte{
		[]byte(`{"actor_type":"human","plan_version":1,"plan_hash":"` + h1 + `","decision":"maybe"}`),
		[]byte(`{"actor_type":"human","plan_version":0,"plan_hash":"` + h1 + `","decision":"approved"}`),
		[]byte(`{"actor_type":"human","plan_version":1,"plan_hash":"","decision":"approved"}`),
		[]byte(`{"approval_id":"../bad","actor_type":"human","plan_version":1,"plan_hash":"` + h1 + `","decision":"approved"}`),
	}
	for i, payload := range badPlanPayloads {
		if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/plan", payload, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("bad plan payload[%d] status = %d, want 400; body=%s", i, rec.Code, rec.Body.String())
		}
	}

	// Invalid publish approval fields -> 400.
	badPubPayloads := [][]byte{
		[]byte(`{"actor_type":"human","diff_sha":"diff-1","head_sha":"head-1","decision":"maybe"}`),
		[]byte(`{"actor_type":"human","diff_sha":"","head_sha":"head-1","decision":"approved"}`),
		[]byte(`{"actor_type":"human","diff_sha":"diff-1","head_sha":"","decision":"approved"}`),
		[]byte(`{"approval_id":"../bad","actor_type":"human","diff_sha":"diff-1","head_sha":"head-1","decision":"approved"}`),
	}
	for i, payload := range badPubPayloads {
		if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", payload, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("bad publish payload[%d] status = %d, want 400; body=%s", i, rec.Code, rec.Body.String())
		}
	}

	// Duplicate explicit approval_id -> 409 Conflict; omitted approver defaults to X-Fragua-Actor.
	dupPayload := []byte(`{"approval_id":"app-fixed-1","actor_type":"human","diff_sha":"diff-1","head_sha":"head-1","decision":"approved"}`)
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", dupPayload, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first publish approval status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var app state.Approval
	if err := json.Unmarshal(rec.Body.Bytes(), &app); err != nil || app.Approver != "seto" {
		t.Fatalf("expected approver to default to X-Fragua-Actor 'seto', got %+v (err=%v)", app, err)
	}
	rec = doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/SMA-170/approvals/publish", dupPayload, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate approval_id status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}

	// Missing task on approval POST -> 404 Not Found.
	missingTaskPub := []byte(`{"actor_type":"human","diff_sha":"diff-1","head_sha":"head-1","decision":"approved"}`)
	if rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/does-not-exist/approvals/publish", missingTaskPub, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing task publish approval status = %d, want 404", rec.Code)
	}
}

func fetchApprovalStatus(t *testing.T, h http.Handler, projectID, taskID string) ApprovalStatusResponse {
	t.Helper()
	rec := doAPIRequest(h, http.MethodGet, "/api/v1/projects/"+projectID+"/tasks/"+taskID+"/approval-status", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET approval-status status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var status ApprovalStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode approval-status: %v", err)
	}
	return status
}

// pipeListener is an in-memory net.Listener backed solely by net.Pipe (zero OS sockets).
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns:  make(chan net.Conn, 8),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Dial() (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	case l.conns <- c2:
		return c1, nil
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	case c := <-l.conns:
		return c, nil
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() {
		close(l.closed)
	})
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return pipeAddr("127.0.0.1:0")
}

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }
