package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/g-latam/fragua/internal/benchmark"
	"github.com/g-latam/fragua/internal/control"
	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/publisher"
	"github.com/g-latam/fragua/internal/recovery"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
)

const (
	// DefaultMaxBodyBytes caps incoming local API JSON request bodies to 64 KiB.
	DefaultMaxBodyBytes int64 = 64 * 1024

	// DefaultManifestPath is the default Lima sandbox manifest checked by GET /api/v1/doctor.
	DefaultManifestPath = "infra/lima/factory.yaml"

	// DefaultFactoryCtlPath is the default factoryctl executable checked by GET /api/v1/doctor.
	DefaultFactoryCtlPath = "infra/lima/factoryctl"

	// DefaultReconcileStaleThreshold is used when POST /reconcile omits stale_threshold_seconds.
	DefaultReconcileStaleThreshold = 5 * time.Minute
)

// ServerConfig configures the local loopback HTTP API server.
type ServerConfig struct {
	Addr                 string
	Auth                 AuthConfig
	Store                *state.FileStore
	Telemetry            *telemetry.Collector
	MaxBodyBytes         int64
	StateDir             string
	ManifestPath         string
	FactoryCtlPath       string
	DoctorFn             func() DoctorResponse
	Reconciler           *recovery.Reconciler
	StopController       *control.StopController
	Clock                func() time.Time
	Getenv               func(string) string
	HTTPClient           *http.Client
	ModelProviderFactory func(ModelProviderRequest) (model.Provider, error)
	SandboxRunnerFactory func(SandboxRunnerRequest) (sandbox.Runner, error)
	BenchmarkVerifier    benchmark.Verifier
	GitPusherFactory     func(GitPusherRequest) (publisher.GitPusher, error)
	GitHubClientFactory  func(GitHubClientRequest) (publisher.GitHubClient, error)
	DefaultTasksDir      string
	DefaultRepoDir       string
	HostProbes           HostProbes
}

// TaskListResponse is returned by GET /api/v1/projects/{projectID}/tasks.
type TaskListResponse struct {
	ProjectID state.ProjectID `json:"project_id"`
	Tasks     []state.Task    `json:"tasks"`
}

// LeaseSummary exposes safe lease metadata without ever leaking Lease.Token.
type LeaseSummary struct {
	Owner       string    `json:"owner"`
	Active      bool      `json:"active"`
	AcquiredAt  time.Time `json:"acquired_at"`
	HeartbeatAt time.Time `json:"heartbeat_at"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// TaskDetailResponse is returned by GET /api/v1/projects/{projectID}/tasks/{taskID}.
type TaskDetailResponse struct {
	state.Task
	HasValidPlanApproval    bool                  `json:"has_valid_plan_approval"`
	HasValidPublishApproval bool                  `json:"has_valid_publish_approval"`
	LeaseActive             bool                  `json:"lease_active"`
	Lease                   *LeaseSummary         `json:"lease,omitempty"`
	Telemetry               *telemetry.TaskRecord `json:"telemetry,omitempty"`
}

// EventListResponse is returned by GET /api/v1/projects/{projectID}/events.
type EventListResponse struct {
	ProjectID state.ProjectID    `json:"project_id"`
	Events    []state.AuditEvent `json:"events"`
}

// ApprovalStatusResponse is returned by GET /api/v1/projects/{projectID}/tasks/{taskID}/approval-status.
type ApprovalStatusResponse struct {
	HasValidPlanApproval    bool   `json:"has_valid_plan_approval"`
	HasValidPublishApproval bool   `json:"has_valid_publish_approval"`
	CurrentPlanVersion      int    `json:"current_plan_version"`
	CurrentPlanHash         string `json:"current_plan_hash,omitempty"`
	DiffSHA                 string `json:"diff_sha"`
	HeadSHA                 string `json:"head_sha"`
}

// PlanApprovalRequest is the JSON body for POST /api/v1/projects/{projectID}/tasks/{taskID}/approvals/plan.
type PlanApprovalRequest struct {
	ApprovalID  state.ApprovalID       `json:"approval_id,omitempty"`
	Approver    string                 `json:"approver,omitempty"`
	ActorType   state.ActorType        `json:"actor_type"`
	PlanVersion int                    `json:"plan_version"`
	PlanHash    string                 `json:"plan_hash"`
	Decision    state.ApprovalDecision `json:"decision"`
	Reason      string                 `json:"reason,omitempty"`
}

// PublishApprovalRequest is the JSON body for POST /api/v1/projects/{projectID}/tasks/{taskID}/approvals/publish.
type PublishApprovalRequest struct {
	ApprovalID state.ApprovalID       `json:"approval_id,omitempty"`
	Approver   string                 `json:"approver,omitempty"`
	ActorType  state.ActorType        `json:"actor_type"`
	DiffSHA    string                 `json:"diff_sha"`
	HeadSHA    string                 `json:"head_sha"`
	Decision   state.ApprovalDecision `json:"decision"`
	Reason     string                 `json:"reason,omitempty"`
}

// Server exposes Fragua's local-only, authenticated approval and state inspection API.
type Server struct {
	addr                       string
	store                      *state.FileStore
	telemetryMu                sync.RWMutex
	telemetry                  *telemetry.Collector
	telemetryBenchmarkComplete bool
	settingsMu                 sync.RWMutex
	hostProbes                 HostProbes
	maxBodyBytes               int64
	stateDir                   string
	manifestPath               string
	factoryCtlPath             string
	doctorFn                   func() DoctorResponse
	reconciler                 *recovery.Reconciler
	stopController             *control.StopController
	clock                      func() time.Time
	getenv                     func(string) string
	httpClient                 *http.Client
	modelProviderFactory       func(ModelProviderRequest) (model.Provider, error)
	sandboxRunnerFactory       func(SandboxRunnerRequest) (sandbox.Runner, error)
	benchmarkVerifier          benchmark.Verifier
	gitPusherFactory           func(GitPusherRequest) (publisher.GitPusher, error)
	gitHubClientFactory        func(GitHubClientRequest) (publisher.GitHubClient, error)
	defaultTasksDir            string
	defaultRepoDir             string
	handler                    http.Handler
}

// NewServer validates configuration and builds a fail-closed local API Server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("api: durable state store must not be nil")
	}
	if cfg.Addr != "" {
		if err := ValidateLoopbackAddr(cfg.Addr); err != nil {
			return nil, err
		}
	}
	mw, err := SecurityMiddleware(cfg.Auth)
	if err != nil {
		return nil, err
	}
	maxBody := cfg.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxBodyBytes
	}
	manifestPath := strings.TrimSpace(cfg.ManifestPath)
	if manifestPath == "" {
		manifestPath = DefaultManifestPath
	}
	factoryCtlPath := strings.TrimSpace(cfg.FactoryCtlPath)
	if factoryCtlPath == "" {
		factoryCtlPath = DefaultFactoryCtlPath
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	getenv := cfg.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	defaultTasksDir := strings.TrimSpace(cfg.DefaultTasksDir)
	if defaultTasksDir == "" {
		defaultTasksDir = benchmark.DefaultTasksDir
	}
	defaultRepoDir := strings.TrimSpace(cfg.DefaultRepoDir)
	if defaultRepoDir == "" {
		defaultRepoDir = benchmark.DefaultRepoDir
	}

	s := &Server{
		addr:                 cfg.Addr,
		store:                cfg.Store,
		telemetry:            cfg.Telemetry,
		maxBodyBytes:         maxBody,
		stateDir:             strings.TrimSpace(cfg.StateDir),
		manifestPath:         manifestPath,
		factoryCtlPath:       factoryCtlPath,
		doctorFn:             cfg.DoctorFn,
		reconciler:           cfg.Reconciler,
		stopController:       cfg.StopController,
		clock:                clock,
		getenv:               getenv,
		httpClient:           cfg.HTTPClient,
		modelProviderFactory: cfg.ModelProviderFactory,
		sandboxRunnerFactory: cfg.SandboxRunnerFactory,
		benchmarkVerifier:    cfg.BenchmarkVerifier,
		gitPusherFactory:     cfg.GitPusherFactory,
		gitHubClientFactory:  cfg.GitHubClientFactory,
		defaultTasksDir:      defaultTasksDir,
		defaultRepoDir:       defaultRepoDir,
		hostProbes:           cfg.HostProbes,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /api/v1/doctor", s.handleDoctor)
	mux.HandleFunc("GET /api/v1/projects", s.handleListProjects)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/tasks", s.handleListTasks)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/tasks", s.handleCreateTask)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/tasks/{taskID}", s.handleGetTask)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/tasks/{taskID}/plans", s.handleRecordPlan)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/tasks/{taskID}/stop", s.handleStopTask)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/tasks/{taskID}/run", s.handleRunTask)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/tasks/{taskID}/publish", s.handlePublishTask)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/reconcile", s.handleReconcileProject)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/events", s.handleListEvents)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/tasks/{taskID}/approvals/plan", s.handlePlanApproval)
	mux.HandleFunc("POST /api/v1/projects/{projectID}/tasks/{taskID}/approvals/publish", s.handlePublishApproval)
	mux.HandleFunc("GET /api/v1/projects/{projectID}/tasks/{taskID}/approval-status", s.handleApprovalStatus)
	mux.HandleFunc("GET /api/v1/telemetry/report", s.handleTelemetryReport)
	mux.HandleFunc("POST /api/v1/model/smoke", s.handleModelSmoke)
	mux.HandleFunc("POST /api/v1/diff", s.handleDiff)
	mux.HandleFunc("POST /api/v1/benchmark/run", s.handleBenchmarkRun)
	mux.HandleFunc("GET /api/v1/settings", s.handleGetSettings)
	mux.HandleFunc("PUT /api/v1/settings", s.handleUpdateSettings)

	s.handler = mw(mux)
	return s, nil
}

// Handler returns the fully protected HTTP handler suitable for http.Server or httptest.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// HTTPServer constructs a hardened *http.Server bound strictly to a validated loopback address.
// It fails closed if addr is empty (and no ServerConfig.Addr was set) or non-loopback.
func (s *Server) HTTPServer(addr string) (*http.Server, error) {
	target := addr
	if target == "" {
		target = s.addr
	}
	if err := ValidateLoopbackAddr(target); err != nil {
		return nil, err
	}
	return &http.Server{
		Addr:              target,
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Minute,
		IdleTimeout:       60 * time.Second,
	}, nil
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseProjectID(w, r)
	if !ok {
		return
	}
	tasks, err := s.store.ListTasks(projectID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, TaskListResponse{
		ProjectID: projectID,
		Tasks:     tasks,
	})
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	projectID, taskID, ok := parseProjectAndTaskID(w, r)
	if !ok {
		return
	}
	task, err := s.store.GetTask(projectID, taskID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	resp := TaskDetailResponse{
		Task:                    task,
		HasValidPlanApproval:    task.HasValidPlanApproval(),
		HasValidPublishApproval: task.HasValidPublishApproval(),
	}
	lease, leaseErr := s.store.InspectLease(projectID, taskID)
	if leaseErr == nil {
		active, err := s.store.IsLeaseActive(projectID, taskID)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		resp.LeaseActive = active
		resp.Lease = &LeaseSummary{
			Owner:       lease.Owner,
			Active:      active,
			AcquiredAt:  lease.AcquiredAt,
			HeartbeatAt: lease.HeartbeatAt,
			ExpiresAt:   lease.ExpiresAt,
		}
	} else if !errors.Is(leaseErr, state.ErrLeaseNotFound) {
		writeStoreError(w, leaseErr)
		return
	}
	if col := s.getTelemetry(); col != nil {
		if rec, found := col.GetTask(string(taskID)); found {
			resp.Telemetry = &rec
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListEvents(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseProjectID(w, r)
	if !ok {
		return
	}
	events, err := s.store.ListEvents(projectID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, EventListResponse{
		ProjectID: projectID,
		Events:    events,
	})
}

func (s *Server) handleApprovalStatus(w http.ResponseWriter, r *http.Request) {
	projectID, taskID, ok := parseProjectAndTaskID(w, r)
	if !ok {
		return
	}
	task, err := s.store.GetTask(projectID, taskID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var currentHash string
	if plan, hasPlan := task.CurrentPlan(); hasPlan {
		currentHash = plan.ContentHash
	}
	writeJSON(w, http.StatusOK, ApprovalStatusResponse{
		HasValidPlanApproval:    task.HasValidPlanApproval(),
		HasValidPublishApproval: task.HasValidPublishApproval(),
		CurrentPlanVersion:      task.CurrentPlanVersion,
		CurrentPlanHash:         currentHash,
		DiffSHA:                 task.DiffSHA,
		HeadSHA:                 task.HeadSHA,
	})
}

func (s *Server) handlePlanApproval(w http.ResponseWriter, r *http.Request) {
	projectID, taskID, ok := parseProjectAndTaskID(w, r)
	if !ok {
		return
	}
	var req PlanApprovalRequest
	if !s.decodeStrictJSON(w, r, &req) {
		return
	}

	headerActor := ActorFromContext(r.Context())
	approver := strings.TrimSpace(req.Approver)
	if approver == "" {
		approver = headerActor
	}

	// Explicit anti-self-approval guard: reject non-human actors with 403 and audit the attempt.
	if err := ValidateHumanActor(req.ActorType); err != nil {
		auditActor := headerActor
		if auditActor == "" {
			auditActor = approver
		}
		_ = s.store.RecordAuditEvent(projectID, taskID, "approval_rejected_non_human", auditActor, map[string]any{
			"scope":        string(state.ApprovalScopePlan),
			"actor_type":   string(req.ActorType),
			"approver":     approver,
			"header_actor": headerActor,
			"plan_version": req.PlanVersion,
			"plan_hash":    req.PlanHash,
			"decision":     string(req.Decision),
			"reason":       "non-human actor forbidden from issuing approvals",
		})
		writeJSONError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
		return
	}

	if !req.Decision.Valid() {
		writeJSONError(w, http.StatusBadRequest, "invalid_decision", "decision must be 'approved' or 'rejected'")
		return
	}
	if req.PlanVersion <= 0 || strings.TrimSpace(req.PlanHash) == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_plan_binding", "plan_version (> 0) and non-empty plan_hash are required")
		return
	}

	approvalID, err := resolveApprovalID("app-plan", req.ApprovalID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_approval_id", err.Error())
		return
	}

	recorded, err := s.store.RecordApproval(projectID, taskID, state.Approval{
		ID:          approvalID,
		Scope:       state.ApprovalScopePlan,
		Approver:    approver,
		ActorType:   req.ActorType,
		PlanVersion: req.PlanVersion,
		PlanHash:    strings.TrimSpace(req.PlanHash),
		Decision:    req.Decision,
		Reason:      req.Reason,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, recorded)
}

func (s *Server) handlePublishApproval(w http.ResponseWriter, r *http.Request) {
	projectID, taskID, ok := parseProjectAndTaskID(w, r)
	if !ok {
		return
	}
	var req PublishApprovalRequest
	if !s.decodeStrictJSON(w, r, &req) {
		return
	}

	headerActor := ActorFromContext(r.Context())
	approver := strings.TrimSpace(req.Approver)
	if approver == "" {
		approver = headerActor
	}

	// Explicit anti-self-approval guard: reject non-human actors with 403 and audit the attempt.
	if err := ValidateHumanActor(req.ActorType); err != nil {
		auditActor := headerActor
		if auditActor == "" {
			auditActor = approver
		}
		_ = s.store.RecordAuditEvent(projectID, taskID, "approval_rejected_non_human", auditActor, map[string]any{
			"scope":        string(state.ApprovalScopePublish),
			"actor_type":   string(req.ActorType),
			"approver":     approver,
			"header_actor": headerActor,
			"diff_sha":     req.DiffSHA,
			"head_sha":     req.HeadSHA,
			"decision":     string(req.Decision),
			"reason":       "non-human actor forbidden from issuing approvals",
		})
		writeJSONError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
		return
	}

	if !req.Decision.Valid() {
		writeJSONError(w, http.StatusBadRequest, "invalid_decision", "decision must be 'approved' or 'rejected'")
		return
	}
	diffSHA := strings.TrimSpace(req.DiffSHA)
	headSHA := strings.TrimSpace(req.HeadSHA)
	if diffSHA == "" || headSHA == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_sha_binding", "both non-empty diff_sha and head_sha are required")
		return
	}

	approvalID, err := resolveApprovalID("app-pub", req.ApprovalID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_approval_id", err.Error())
		return
	}

	recorded, err := s.store.RecordApproval(projectID, taskID, state.Approval{
		ID:           approvalID,
		Scope:        state.ApprovalScopePublish,
		Approver:     approver,
		ActorType:    req.ActorType,
		TargetSHA:    headSHA,
		BoundDiffSHA: diffSHA,
		BoundHeadSHA: headSHA,
		Decision:     req.Decision,
		Reason:       req.Reason,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, recorded)
}

func (s *Server) decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", "request body must not be empty")
		return false
	}
	limited := http.MaxBytesReader(w, r.Body, s.maxBodyBytes)
	defer limited.Close()

	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "body_too_large", fmt.Sprintf("request body exceeds %d bytes", s.maxBodyBytes))
			return false
		}
		writeJSONError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON payload: %v", err))
		return false
	}

	// Reject any trailing tokens after the primary JSON object.
	var extra struct{}
	if err := dec.Decode(&extra); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", "request body must contain a single JSON object")
		return false
	}
	return true
}

func (s *Server) decodeOptionalStrictJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		return true
	}
	limited := http.MaxBytesReader(w, r.Body, s.maxBodyBytes)
	defer limited.Close()

	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "body_too_large", fmt.Sprintf("request body exceeds %d bytes", s.maxBodyBytes))
			return false
		}
		writeJSONError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON payload: %v", err))
		return false
	}

	var extra struct{}
	if err := dec.Decode(&extra); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", "request body must contain a single JSON object")
		return false
	}
	return true
}

func parseProjectID(w http.ResponseWriter, r *http.Request) (state.ProjectID, bool) {
	projectID := state.ProjectID(r.PathValue("projectID"))
	if err := projectID.Validate(); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_project_id", err.Error())
		return "", false
	}
	return projectID, true
}

func parseProjectAndTaskID(w http.ResponseWriter, r *http.Request) (state.ProjectID, state.TaskID, bool) {
	projectID, ok := parseProjectID(w, r)
	if !ok {
		return "", "", false
	}
	taskID := state.TaskID(r.PathValue("taskID"))
	if err := taskID.Validate(); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_task_id", err.Error())
		return "", "", false
	}
	return projectID, taskID, true
}

func resolveApprovalID(prefix string, provided state.ApprovalID) (state.ApprovalID, error) {
	if provided != "" {
		if err := provided.Validate(); err != nil {
			return "", err
		}
		return provided, nil
	}
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate approval id: %w", err)
	}
	return state.ApprovalID(prefix + "-" + hex.EncodeToString(buf[:])), nil
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, state.ErrInvalidID), errors.Is(err, state.ErrInvalidRecord), errors.Is(err, state.ErrInvalidStatus):
		writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, state.ErrTaskNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, state.ErrSelfApprovalForbidden):
		writeJSONError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
	case errors.Is(err, state.ErrTaskAlreadyExists):
		writeJSONError(w, http.StatusConflict, "task_already_exists", err.Error())
	case errors.Is(err, state.ErrInvalidApproval), errors.Is(err, state.ErrDuplicateRecord):
		writeJSONError(w, http.StatusConflict, "approval_conflict", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "internal state store error")
	}
}
