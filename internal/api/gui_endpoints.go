package api

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/g-latam/fragua/internal/control"
	"github.com/g-latam/fragua/internal/recovery"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
)

const maxStaleThresholdSeconds int64 = math.MaxInt64 / int64(time.Second)

// DoctorCheck represents a single read-only environment prerequisite check.
type DoctorCheck struct {
	Name    string `json:"name"`
	Passed  bool   `json:"passed"`
	Details string `json:"details"`
}

// DoctorRuntimeSummary reports Fragua's approved SMA-159 / SH0-05 Lima/VZ sandbox profile.
type DoctorRuntimeSummary struct {
	Driver      string `json:"driver"`
	Arch        string `json:"arch"`
	CPUs        int    `json:"cpus"`
	Memory      string `json:"memory"`
	Disk        string `json:"disk"`
	Concurrency int    `json:"concurrency"`
}

// DoctorResponse is returned by GET /api/v1/doctor.
type DoctorResponse struct {
	OK      bool                 `json:"ok"`
	Checks  []DoctorCheck        `json:"checks"`
	Runtime DoctorRuntimeSummary `json:"runtime"`
}

// ProjectListResponse is returned by GET /api/v1/projects.
type ProjectListResponse struct {
	Projects []state.ProjectID `json:"projects"`
}

// CreateTaskRequest is the JSON body for POST /api/v1/projects/{projectID}/tasks.
type CreateTaskRequest struct {
	ID          state.TaskID `json:"id"`
	Title       string       `json:"title"`
	Description string       `json:"description,omitempty"`
	BudgetUSD   float64      `json:"budget_usd,omitempty"`
	Actor       string       `json:"actor,omitempty"`
}

// CreateTaskResponse is returned by POST /api/v1/projects/{projectID}/tasks.
type CreateTaskResponse struct {
	state.Task
	BudgetUSD float64 `json:"budget_usd,omitempty"`
}

// RecordPlanRequest is the JSON body for POST /api/v1/projects/{projectID}/tasks/{taskID}/plans.
type RecordPlanRequest struct {
	Summary string   `json:"summary"`
	Files   []string `json:"files,omitempty"`
	Actor   string   `json:"actor,omitempty"`
}

// RecordPlanResponse is returned by POST /api/v1/projects/{projectID}/tasks/{taskID}/plans.
type RecordPlanResponse struct {
	ProjectID   state.ProjectID `json:"project_id"`
	TaskID      state.TaskID    `json:"task_id"`
	PlanVersion int             `json:"plan_version"`
	PlanHash    string          `json:"plan_hash"`
	Summary     string          `json:"summary"`
	Files       []string        `json:"files,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
}

// StopTaskRequest is the JSON body for POST /api/v1/projects/{projectID}/tasks/{taskID}/stop.
type StopTaskRequest struct {
	Actor     string          `json:"actor,omitempty"`
	ActorType state.ActorType `json:"actor_type,omitempty"`
	Reason    string          `json:"reason"`
}

// ReconcileRequest is the optional JSON body for POST /api/v1/projects/{projectID}/reconcile.
type ReconcileRequest struct {
	StaleThresholdSeconds *int64 `json:"stale_threshold_seconds,omitempty"`
}

// ReconcileResponse is returned by POST /api/v1/projects/{projectID}/reconcile.
type ReconcileResponse struct {
	ProjectID            state.ProjectID             `json:"project_id"`
	Outcomes             []recovery.ReconcileOutcome `json:"outcomes"`
	HostAvailabilityNote string                      `json:"host_availability_note"`
}

// DefaultDoctorRuntime returns the approved SMA-159 / SH0-05 Lima/VZ runtime profile.
func DefaultDoctorRuntime() DoctorRuntimeSummary {
	return DoctorRuntimeSummary{
		Driver:      "vz",
		Arch:        "aarch64",
		CPUs:        sandbox.MaxCPUs,
		Memory:      fmt.Sprintf("%dGiB", sandbox.MaxMemoryGiB),
		Disk:        fmt.Sprintf("%dGiB", sandbox.MaxDiskGiB),
		Concurrency: 1,
	}
}

func (s *Server) handleDoctor(w http.ResponseWriter, _ *http.Request) {
	if s.doctorFn != nil {
		resp := s.doctorFn()
		if resp.Checks == nil {
			resp.Checks = []DoctorCheck{}
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	checks := []DoctorCheck{
		checkLimaManifest(s.manifestPath),
		checkFactoryctl(s.factoryCtlPath),
	}
	allPassed := true
	for _, c := range checks {
		if !c.Passed {
			allPassed = false
		}
	}

	writeJSON(w, http.StatusOK, DoctorResponse{
		OK:      allPassed,
		Checks:  checks,
		Runtime: DefaultDoctorRuntime(),
	})
}

func checkLimaManifest(path string) DoctorCheck {
	if err := sandbox.ValidateLimaManifestFile(path); err != nil {
		return DoctorCheck{
			Name:    "lima-manifest",
			Passed:  false,
			Details: err.Error(),
		}
	}
	return DoctorCheck{
		Name:    "lima-manifest",
		Passed:  true,
		Details: fmt.Sprintf("validated %s", path),
	}
}

func checkFactoryctl(path string) DoctorCheck {
	info, err := os.Stat(path)
	if err != nil {
		return DoctorCheck{
			Name:    "factoryctl",
			Passed:  false,
			Details: fmt.Sprintf("stat %q: %v", path, err),
		}
	}
	if info.IsDir() {
		return DoctorCheck{
			Name:    "factoryctl",
			Passed:  false,
			Details: fmt.Sprintf("%q is a directory, expected executable file", path),
		}
	}
	if info.Mode()&0o111 == 0 {
		return DoctorCheck{
			Name:    "factoryctl",
			Passed:  false,
			Details: fmt.Sprintf("%q is not executable (mode %04o)", path, info.Mode().Perm()),
		}
	}
	return DoctorCheck{
		Name:    "factoryctl",
		Passed:  true,
		Details: fmt.Sprintf("executable present at %s (mode %04o)", path, info.Mode().Perm()),
	}
}

func (s *Server) handleListProjects(w http.ResponseWriter, _ *http.Request) {
	projects, err := s.store.ListProjects()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if projects == nil {
		projects = []state.ProjectID{}
	}
	writeJSON(w, http.StatusOK, ProjectListResponse{
		Projects: projects,
	})
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseProjectID(w, r)
	if !ok {
		return
	}
	var req CreateTaskRequest
	if !s.decodeStrictJSON(w, r, &req) {
		return
	}
	if err := req.ID.Validate(); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_task_id", err.Error())
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "title must not be empty")
		return
	}
	if math.IsNaN(req.BudgetUSD) || math.IsInf(req.BudgetUSD, 0) || req.BudgetUSD < 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_budget", "budget_usd must be a finite non-negative number")
		return
	}

	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = ActorFromContext(r.Context())
	}

	created, err := s.store.CreateTask(state.Task{
		ID:          req.ID,
		ProjectID:   projectID,
		Title:       title,
		Description: strings.TrimSpace(req.Description),
	}, actor)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	if req.BudgetUSD > 0 {
		if err := s.store.RecordAuditEvent(created.ProjectID, created.ID, "task_budget_configured", actor, map[string]any{
			"budget_usd": req.BudgetUSD,
		}); err != nil {
			writeStoreError(w, err)
			return
		}
	}

	writeJSON(w, http.StatusCreated, CreateTaskResponse{
		Task:      created,
		BudgetUSD: req.BudgetUSD,
	})
}

func (s *Server) handleRecordPlan(w http.ResponseWriter, r *http.Request) {
	projectID, taskID, ok := parseProjectAndTaskID(w, r)
	if !ok {
		return
	}
	var req RecordPlanRequest
	if !s.decodeStrictJSON(w, r, &req) {
		return
	}

	cleanSummary := strings.TrimSpace(req.Summary)
	if cleanSummary == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_plan", "summary must not be empty")
		return
	}

	files := sanitizePlanFiles(req.Files)
	planHash := computePlanHash(cleanSummary, files)

	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = ActorFromContext(r.Context())
	}

	rev, err := s.store.RecordPlan(projectID, taskID, state.PlanRevision{
		Summary:     cleanSummary,
		ContentHash: planHash,
	}, actor)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, RecordPlanResponse{
		ProjectID:   projectID,
		TaskID:      taskID,
		PlanVersion: rev.Version,
		PlanHash:    rev.ContentHash,
		Summary:     rev.Summary,
		Files:       files,
		CreatedAt:   rev.CreatedAt,
	})
}

func sanitizePlanFiles(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, f := range raw {
		trimmed := strings.TrimSpace(f)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func computePlanHash(summary string, files []string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(summary))
	if len(files) > 0 {
		b.WriteString("\nfiles:\n")
		for _, f := range files {
			b.WriteString(f)
			b.WriteByte('\n')
		}
	}
	return state.ComputeSHA256([]byte(b.String()))
}

func (s *Server) handleStopTask(w http.ResponseWriter, r *http.Request) {
	projectID, taskID, ok := parseProjectAndTaskID(w, r)
	if !ok {
		return
	}
	if s.stopController == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "stop_unavailable", "stop controller is not configured on this server")
		return
	}

	var req StopTaskRequest
	if !s.decodeStrictJSON(w, r, &req) {
		return
	}

	if req.ActorType != "" {
		if err := ValidateHumanActor(req.ActorType); err != nil {
			writeJSONError(w, http.StatusForbidden, "human_actor_required", err.Error())
			return
		}
	}

	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = ActorFromContext(r.Context())
	}
	reason := strings.TrimSpace(req.Reason)
	if actor == "" || reason == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_stop_request", "non-empty human actor and reason are required")
		return
	}

	report, err := s.stopController.StopTask(r.Context(), control.StopRequest{
		ProjectID: projectID,
		TaskID:    taskID,
		Actor:     actor,
		Reason:    reason,
	})
	if err != nil {
		if report.StopLatchPersisted {
			report.ExternalReverted = false
			writeJSON(w, http.StatusInternalServerError, report)
			return
		}
		if errors.Is(err, control.ErrInvalidTaskState) {
			writeJSONError(w, http.StatusConflict, "invalid_task_state", err.Error())
			return
		}
		writeStoreError(w, err)
		return
	}

	report.ExternalReverted = false
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleReconcileProject(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseProjectID(w, r)
	if !ok {
		return
	}
	if s.reconciler == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "reconciler_unavailable", "reconciler is not configured on this server")
		return
	}

	var req ReconcileRequest
	if !s.decodeOptionalStrictJSON(w, r, &req) {
		return
	}

	staleThreshold := DefaultReconcileStaleThreshold
	if req.StaleThresholdSeconds != nil {
		secs := *req.StaleThresholdSeconds
		if secs <= 0 || secs > maxStaleThresholdSeconds {
			writeJSONError(w, http.StatusBadRequest, "invalid_stale_threshold", "stale_threshold_seconds must be > 0")
			return
		}
		staleThreshold = time.Duration(secs) * time.Second
	}

	outcomes, err := s.reconciler.ReconcileProject(r.Context(), projectID, staleThreshold)
	if err != nil {
		if errors.Is(err, recovery.ErrInvalidReconciler) || errors.Is(err, state.ErrInvalidID) {
			writeJSONError(w, http.StatusBadRequest, "invalid_reconcile_request", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "reconcile_error", err.Error())
		return
	}
	if outcomes == nil {
		outcomes = []recovery.ReconcileOutcome{}
	}

	writeJSON(w, http.StatusOK, ReconcileResponse{
		ProjectID:            projectID,
		Outcomes:             outcomes,
		HostAvailabilityNote: recovery.LocalHostAvailabilityNote,
	})
}

func (s *Server) handleTelemetryReport(w http.ResponseWriter, _ *http.Request) {
	col, benchComplete := s.getTelemetryState()
	if col == nil {
		col = telemetry.NewCollector()
	}
	report, err := telemetry.BuildReport(col, telemetry.ReportOptions{
		BenchmarkComplete: benchComplete,
		GeneratedAt:       s.clock().UTC(),
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "telemetry_report_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}
