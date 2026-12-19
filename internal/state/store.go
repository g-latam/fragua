package state

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// StoreOption configures a FileStore.
type StoreOption func(*storeConfig)

type storeConfig struct {
	clock                 func() time.Time
	projectConcurrencyOne bool
}

// WithClock injects a deterministic clock function for task timestamps, events, and leases.
func WithClock(fn func() time.Time) StoreOption {
	return func(c *storeConfig) {
		if fn != nil {
			c.clock = fn
		}
	}
}

// WithProjectConcurrencyOne enforces at most one active execution lease per project.
func WithProjectConcurrencyOne(enabled bool) StoreOption {
	return func(c *storeConfig) {
		c.projectConcurrencyOne = enabled
	}
}

// StartAttemptInput carries parameters for starting a new bounded execution attempt on a task.
type StartAttemptInput struct {
	AttemptID AttemptID
	Actor     string
	BaseSHA   string
	DiffSHA   string
	HeadSHA   string
}

// FileStore is a durable, local filesystem-backed state store isolated strictly per project.
// Snapshots are persisted via atomic temp-file + fsync + os.Rename, and every state mutation
// is recorded in an append-only per-project events.jsonl audit ledger.
type FileStore struct {
	mu      sync.Mutex
	rootDir string
	clock   func() time.Time
	leases  *LeaseManager
	seqByPr map[ProjectID]uint64
}

// NewFileStore opens or initializes a durable FileStore rooted at rootDir.
func NewFileStore(rootDir string, opts ...StoreOption) (*FileStore, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, fmt.Errorf("%w: rootDir must not be empty", ErrInvalidRecord)
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("state: resolve rootDir: %w", err)
	}

	cfg := storeConfig{
		clock: func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	leaseMgr, err := NewLeaseManager(
		absRoot,
		WithLeaseClock(cfg.clock),
		WithLeaseProjectConcurrencyOne(cfg.projectConcurrencyOne),
	)
	if err != nil {
		return nil, err
	}

	return &FileStore{
		rootDir: absRoot,
		clock:   cfg.clock,
		leases:  leaseMgr,
		seqByPr: make(map[ProjectID]uint64),
	}, nil
}

func (s *FileStore) now() time.Time {
	return s.clock().UTC()
}

// CreateTask creates and durably persists a new Task inside its isolated project directory.
func (s *FileStore) CreateTask(task Task, actor string) (Task, error) {
	if err := task.ProjectID.Validate(); err != nil {
		return Task{}, err
	}
	if err := task.ID.Validate(); err != nil {
		return Task{}, err
	}
	if strings.TrimSpace(task.Title) == "" {
		return Task{}, fmt.Errorf("%w: task title must not be empty", ErrInvalidRecord)
	}
	if task.ExecutionStatus == "" {
		task.ExecutionStatus = ExecutionQueued
	}
	if task.ExecutionStatus != ExecutionQueued {
		return Task{}, fmt.Errorf("%w: new task must start in %q, got %q", ErrInvalidStatus, ExecutionQueued, task.ExecutionStatus)
	}
	if task.CIStatus == "" {
		task.CIStatus = CINotRun
	}
	if !task.CIStatus.Valid() {
		return Task{}, fmt.Errorf("%w: invalid initial CI status %q", ErrInvalidStatus, task.CIStatus)
	}
	if task.AcceptanceStatus == "" {
		task.AcceptanceStatus = AcceptancePending
	}
	if !task.AcceptanceStatus.Valid() {
		return Task{}, fmt.Errorf("%w: invalid initial acceptance status %q", ErrInvalidStatus, task.AcceptanceStatus)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	taskPath, err := s.taskFilePath(task.ProjectID, task.ID)
	if err != nil {
		return Task{}, err
	}
	if _, err := os.Stat(taskPath); err == nil {
		return Task{}, fmt.Errorf("%w: %s/%s", ErrTaskAlreadyExists, task.ProjectID, task.ID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return Task{}, fmt.Errorf("state: stat task: %w", err)
	}

	now := s.now()
	task.CreatedAt = now
	task.UpdatedAt = now
	task.CurrentPlanVersion = 0
	task.Plans = nil
	task.Approvals = nil
	task.Attempts = nil
	task.Artifacts = nil

	if err := s.writeTaskLocked(task); err != nil {
		return Task{}, err
	}
	if err := s.appendEventLocked(task.ProjectID, task.ID, "task_created", actor, map[string]any{
		"title": task.Title,
	}); err != nil {
		return Task{}, err
	}
	return s.readTaskLocked(task.ProjectID, task.ID)
}

// GetTask loads a single durable Task scoped strictly to projectID.
func (s *FileStore) GetTask(projectID ProjectID, taskID TaskID) (Task, error) {
	if err := projectID.Validate(); err != nil {
		return Task{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Task{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.readTaskLocked(projectID, taskID)
}

// ListProjects returns all valid project identifiers persisted under rootDir, sorted deterministically.
func (s *FileStore) ListProjects() ([]ProjectID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	projectsDir := filepath.Join(s.rootDir, "projects")
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []ProjectID{}, nil
		}
		return nil, fmt.Errorf("state: read projects dir: %w", err)
	}

	projects := make([]ProjectID, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid := ProjectID(entry.Name())
		if err := pid.Validate(); err != nil {
			continue
		}
		projects = append(projects, pid)
	}
	sort.Slice(projects, func(i, j int) bool {
		return projects[i] < projects[j]
	})
	return projects, nil
}

// ListTasks returns all Tasks belonging strictly to projectID, sorted deterministically.
func (s *FileStore) ListTasks(projectID ProjectID) ([]Task, error) {
	if err := projectID.Validate(); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tasksDir, err := projectSubpath(s.rootDir, projectID, "tasks")
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Task{}, nil
		}
		return nil, fmt.Errorf("state: read tasks dir: %w", err)
	}

	out := make([]Task, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		taskID := TaskID(strings.TrimSuffix(entry.Name(), ".json"))
		task, err := s.readTaskLocked(projectID, taskID)
		if err != nil {
			if errors.Is(err, ErrTaskNotFound) {
				continue
			}
			return nil, err
		}
		out = append(out, task)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// RecordPlan appends a new monotonically versioned PlanRevision, invalidating any prior plan approval.
func (s *FileStore) RecordPlan(projectID ProjectID, taskID TaskID, rev PlanRevision, actor string) (PlanRevision, error) {
	if err := projectID.Validate(); err != nil {
		return PlanRevision{}, err
	}
	if err := taskID.Validate(); err != nil {
		return PlanRevision{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.readTaskLocked(projectID, taskID)
	if err != nil {
		return PlanRevision{}, err
	}

	nextVersion := task.CurrentPlanVersion + 1
	if rev.Version == 0 {
		rev.Version = nextVersion
	} else if rev.Version != nextVersion {
		return PlanRevision{}, fmt.Errorf("%w: expected plan version %d, got %d", ErrInvalidRecord, nextVersion, rev.Version)
	}
	if err := rev.Validate(); err != nil {
		return PlanRevision{}, err
	}

	now := s.now()
	if rev.CreatedAt.IsZero() {
		rev.CreatedAt = now
	} else {
		rev.CreatedAt = rev.CreatedAt.UTC()
	}

	task.Plans = append(task.Plans, rev)
	task.CurrentPlanVersion = rev.Version
	task.UpdatedAt = now

	if err := s.writeTaskLocked(task); err != nil {
		return PlanRevision{}, err
	}
	if err := s.appendEventLocked(projectID, taskID, "plan_recorded", actor, map[string]any{
		"version":      rev.Version,
		"content_hash": rev.ContentHash,
	}); err != nil {
		return PlanRevision{}, err
	}
	return rev, nil
}

// RecordApproval records a human-only approval/rejection bound to the current plan or current SHAs.
func (s *FileStore) RecordApproval(projectID ProjectID, taskID TaskID, approval Approval) (Approval, error) {
	if err := projectID.Validate(); err != nil {
		return Approval{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Approval{}, err
	}
	if err := approval.Validate(); err != nil {
		return Approval{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.readTaskLocked(projectID, taskID)
	if err != nil {
		return Approval{}, err
	}

	for _, existing := range task.Approvals {
		if existing.ID == approval.ID {
			return Approval{}, fmt.Errorf("%w: approval %q already exists", ErrDuplicateRecord, approval.ID)
		}
	}

	switch approval.Scope {
	case ApprovalScopePlan:
		plan, ok := task.CurrentPlan()
		if !ok {
			return Approval{}, fmt.Errorf("%w: cannot approve plan before a plan revision is recorded", ErrInvalidApproval)
		}
		if approval.PlanVersion != plan.Version || approval.PlanHash != plan.ContentHash {
			return Approval{}, fmt.Errorf("%w: plan approval (v%d, %s) does not match current plan (v%d, %s)",
				ErrInvalidApproval, approval.PlanVersion, approval.PlanHash, plan.Version, plan.ContentHash)
		}
	case ApprovalScopePublish:
		if task.DiffSHA == "" && task.HeadSHA == "" {
			return Approval{}, fmt.Errorf("%w: cannot issue publish approval without diff_sha or head_sha", ErrInvalidApproval)
		}
		if approval.TargetSHA != task.HeadSHA && approval.TargetSHA != task.DiffSHA {
			return Approval{}, fmt.Errorf("%w: publish target_sha %q matches neither current diff_sha %q nor head_sha %q",
				ErrInvalidApproval, approval.TargetSHA, task.DiffSHA, task.HeadSHA)
		}
		if approval.BoundDiffSHA != "" && approval.BoundDiffSHA != task.DiffSHA {
			return Approval{}, fmt.Errorf("%w: publish bound_diff_sha %q does not match current diff_sha %q",
				ErrInvalidApproval, approval.BoundDiffSHA, task.DiffSHA)
		}
		if approval.BoundHeadSHA != "" && approval.BoundHeadSHA != task.HeadSHA {
			return Approval{}, fmt.Errorf("%w: publish bound_head_sha %q does not match current head_sha %q",
				ErrInvalidApproval, approval.BoundHeadSHA, task.HeadSHA)
		}
		approval.BoundDiffSHA = task.DiffSHA
		approval.BoundHeadSHA = task.HeadSHA
	}

	now := s.now()
	if approval.CreatedAt.IsZero() {
		approval.CreatedAt = now
	} else {
		approval.CreatedAt = approval.CreatedAt.UTC()
	}

	task.Approvals = append(task.Approvals, approval)
	task.UpdatedAt = now

	if err := s.writeTaskLocked(task); err != nil {
		return Approval{}, err
	}
	if err := s.appendEventLocked(projectID, taskID, "approval_recorded", approval.Approver, map[string]any{
		"approval_id":  string(approval.ID),
		"scope":        string(approval.Scope),
		"actor_type":   string(approval.ActorType),
		"decision":     string(approval.Decision),
		"plan_version": approval.PlanVersion,
		"target_sha":   approval.TargetSHA,
	}); err != nil {
		return Approval{}, err
	}
	return approval, nil
}

// HasValidPlanApproval reports whether the task currently holds a valid human plan approval
// matching its latest PlanRevision version and content hash.
func (s *FileStore) HasValidPlanApproval(projectID ProjectID, taskID TaskID) (bool, error) {
	task, err := s.GetTask(projectID, taskID)
	if err != nil {
		return false, err
	}
	return task.HasValidPlanApproval(), nil
}

// HasValidPublishApproval reports whether the task currently holds a valid human publish approval
// matching its current DiffSHA and HeadSHA.
func (s *FileStore) HasValidPublishApproval(projectID ProjectID, taskID TaskID) (bool, error) {
	task, err := s.GetTask(projectID, taskID)
	if err != nil {
		return false, err
	}
	return task.HasValidPublishApproval(), nil
}

// UpdateTaskSHAs updates non-empty BaseSHA, DiffSHA, and/or HeadSHA on the task (and its latest attempt),
// automatically invalidating any publish approval bound to previous SHAs.
func (s *FileStore) UpdateTaskSHAs(projectID ProjectID, taskID TaskID, baseSHA, diffSHA, headSHA string, actor string) (Task, error) {
	if err := projectID.Validate(); err != nil {
		return Task{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Task{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.readTaskLocked(projectID, taskID)
	if err != nil {
		return Task{}, err
	}

	if baseSHA != "" {
		task.BaseSHA = baseSHA
	}
	if diffSHA != "" {
		task.DiffSHA = diffSHA
	}
	if headSHA != "" {
		task.HeadSHA = headSHA
	}
	if len(task.Attempts) > 0 {
		last := &task.Attempts[len(task.Attempts)-1]
		if baseSHA != "" {
			last.BaseSHA = baseSHA
		}
		if diffSHA != "" {
			last.DiffSHA = diffSHA
		}
		if headSHA != "" {
			last.HeadSHA = headSHA
		}
	}

	task.UpdatedAt = s.now()
	if err := s.writeTaskLocked(task); err != nil {
		return Task{}, err
	}
	if err := s.appendEventLocked(projectID, taskID, "shas_updated", actor, map[string]any{
		"base_sha": task.BaseSHA,
		"diff_sha": task.DiffSHA,
		"head_sha": task.HeadSHA,
	}); err != nil {
		return Task{}, err
	}
	return s.readTaskLocked(projectID, taskID)
}

// StartAttempt begins a new bounded execution attempt. It enforces both the execution FSM
// (cannot jump from queued/planning) and a valid human plan approval for the current plan revision.
func (s *FileStore) StartAttempt(projectID ProjectID, taskID TaskID, input StartAttemptInput) (Attempt, error) {
	if err := projectID.Validate(); err != nil {
		return Attempt{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Attempt{}, err
	}
	if err := input.AttemptID.Validate(); err != nil {
		return Attempt{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.readTaskLocked(projectID, taskID)
	if err != nil {
		return Attempt{}, err
	}

	for _, existing := range task.Attempts {
		if existing.ID == input.AttemptID {
			return Attempt{}, fmt.Errorf("%w: attempt %q already exists", ErrDuplicateRecord, input.AttemptID)
		}
	}

	if err := ValidateExecutionTransition(task.ExecutionStatus, ExecutionRunning); err != nil {
		return Attempt{}, err
	}
	if !task.HasValidPlanApproval() {
		return Attempt{}, fmt.Errorf("%w: task %s/%s lacks valid human plan approval for plan v%d",
			ErrApprovalRequired, projectID, taskID, task.CurrentPlanVersion)
	}

	plan, _ := task.CurrentPlan()
	now := s.now()

	baseSHA := task.BaseSHA
	if input.BaseSHA != "" {
		baseSHA = input.BaseSHA
		task.BaseSHA = baseSHA
	}
	diffSHA := task.DiffSHA
	if input.DiffSHA != "" {
		diffSHA = input.DiffSHA
		task.DiffSHA = diffSHA
	}
	headSHA := task.HeadSHA
	if input.HeadSHA != "" {
		headSHA = input.HeadSHA
		task.HeadSHA = headSHA
	}

	attempt := Attempt{
		ID:              input.AttemptID,
		Number:          len(task.Attempts) + 1,
		ExecutionStatus: ExecutionRunning,
		CIStatus:        CINotRun,
		BaseSHA:         baseSHA,
		DiffSHA:         diffSHA,
		HeadSHA:         headSHA,
		PlanVersion:     plan.Version,
		PlanHash:        plan.ContentHash,
		StartedAt:       now,
	}

	fromStatus := task.ExecutionStatus
	task.Attempts = append(task.Attempts, attempt)
	task.ExecutionStatus = ExecutionRunning
	task.UpdatedAt = now

	if err := s.writeTaskLocked(task); err != nil {
		return Attempt{}, err
	}
	if err := s.appendEventLocked(projectID, taskID, "attempt_started", input.Actor, map[string]any{
		"attempt_id":   string(attempt.ID),
		"number":       attempt.Number,
		"from_status":  string(fromStatus),
		"plan_version": attempt.PlanVersion,
		"plan_hash":    attempt.PlanHash,
	}); err != nil {
		return Attempt{}, err
	}
	return attempt, nil
}

// TransitionExecution validates and persists an ExecutionStatus transition without touching CIStatus or AcceptanceStatus.
func (s *FileStore) TransitionExecution(projectID ProjectID, taskID TaskID, to ExecutionStatus, reason string, actor string) (Task, error) {
	if err := projectID.Validate(); err != nil {
		return Task{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Task{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.readTaskLocked(projectID, taskID)
	if err != nil {
		return Task{}, err
	}

	from := task.ExecutionStatus
	if err := ValidateExecutionTransition(from, to); err != nil {
		return Task{}, err
	}

	if to == ExecutionRunning && !task.HasValidPlanApproval() {
		return Task{}, fmt.Errorf("%w: cannot enter running without valid human plan approval", ErrApprovalRequired)
	}

	if to == ExecutionCompleted && len(task.Attempts) > 0 {
		last := task.Attempts[len(task.Attempts)-1]
		if last.HasUnresolvedUncertainOps() {
			return Task{}, fmt.Errorf("%w: attempt %s has unresolved uncertain operations", ErrUnresolvedUncertainOp, last.ID)
		}
	}

	now := s.now()
	task.ExecutionStatus = to
	task.UpdatedAt = now

	if len(task.Attempts) > 0 {
		last := &task.Attempts[len(task.Attempts)-1]
		if last.ExecutionStatus == ExecutionRunning || last.ExecutionStatus == ExecutionInterrupted || last.ExecutionStatus == ExecutionUnknown {
			switch to {
			case ExecutionCompleted, ExecutionFailed, ExecutionInterrupted, ExecutionUnknown, ExecutionStopped:
				last.ExecutionStatus = to
				finished := now
				last.FinishedAt = &finished
			case ExecutionRunning:
				last.ExecutionStatus = ExecutionRunning
				last.FinishedAt = nil
			}
		}
	}

	if err := s.writeTaskLocked(task); err != nil {
		return Task{}, err
	}
	if err := s.appendEventLocked(projectID, taskID, "execution_transitioned", actor, map[string]any{
		"from":   string(from),
		"to":     string(to),
		"reason": reason,
	}); err != nil {
		return Task{}, err
	}
	return s.readTaskLocked(projectID, taskID)
}

// RecordUncertainOp records a side-effecting operation whose outcome could not be confirmed.
func (s *FileStore) RecordUncertainOp(projectID ProjectID, taskID TaskID, attemptID AttemptID, op UncertainOperation, actor string) (UncertainOperation, error) {
	if err := projectID.Validate(); err != nil {
		return UncertainOperation{}, err
	}
	if err := taskID.Validate(); err != nil {
		return UncertainOperation{}, err
	}
	if err := attemptID.Validate(); err != nil {
		return UncertainOperation{}, err
	}
	if op.Outcome == "" {
		op.Outcome = OutcomeUnknown
	}
	if err := op.Validate(); err != nil {
		return UncertainOperation{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.readTaskLocked(projectID, taskID)
	if err != nil {
		return UncertainOperation{}, err
	}

	attIdx := findAttemptIndex(task.Attempts, attemptID)
	if attIdx < 0 {
		return UncertainOperation{}, fmt.Errorf("%w: %s", ErrAttemptNotFound, attemptID)
	}
	for _, existing := range task.Attempts[attIdx].UncertainOps {
		if existing.ID == op.ID {
			return UncertainOperation{}, fmt.Errorf("%w: uncertain operation %q already exists", ErrDuplicateRecord, op.ID)
		}
	}

	now := s.now()
	if op.StartedAt.IsZero() {
		op.StartedAt = now
	} else {
		op.StartedAt = op.StartedAt.UTC()
	}

	task.Attempts[attIdx].UncertainOps = append(task.Attempts[attIdx].UncertainOps, op)
	task.UpdatedAt = now

	if err := s.writeTaskLocked(task); err != nil {
		return UncertainOperation{}, err
	}
	if err := s.appendEventLocked(projectID, taskID, "uncertain_op_recorded", actor, map[string]any{
		"attempt_id": string(attemptID),
		"op_id":      op.ID,
		"kind":       op.Kind,
		"outcome":    string(op.Outcome),
	}); err != nil {
		return UncertainOperation{}, err
	}
	return op, nil
}

// ResolveUncertainOp records reconciliation confirmation for a previously uncertain operation.
func (s *FileStore) ResolveUncertainOp(projectID ProjectID, taskID TaskID, attemptID AttemptID, opID string, outcome UncertainOutcome, notes string, actor string) (UncertainOperation, error) {
	if err := projectID.Validate(); err != nil {
		return UncertainOperation{}, err
	}
	if err := taskID.Validate(); err != nil {
		return UncertainOperation{}, err
	}
	if err := attemptID.Validate(); err != nil {
		return UncertainOperation{}, err
	}
	if err := ValidateID(opID); err != nil {
		return UncertainOperation{}, err
	}
	if outcome != OutcomeConfirmedApplied && outcome != OutcomeConfirmedNotApplied {
		return UncertainOperation{}, fmt.Errorf("%w: resolution outcome must be confirmed_applied or confirmed_not_applied, got %q", ErrInvalidRecord, outcome)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.readTaskLocked(projectID, taskID)
	if err != nil {
		return UncertainOperation{}, err
	}

	attIdx := findAttemptIndex(task.Attempts, attemptID)
	if attIdx < 0 {
		return UncertainOperation{}, fmt.Errorf("%w: %s", ErrAttemptNotFound, attemptID)
	}

	opIdx := -1
	for i := range task.Attempts[attIdx].UncertainOps {
		if task.Attempts[attIdx].UncertainOps[i].ID == opID {
			opIdx = i
			break
		}
	}
	if opIdx < 0 {
		return UncertainOperation{}, fmt.Errorf("%w: %s", ErrUncertainOpNotFound, opID)
	}

	now := s.now()
	resolvedAt := now
	op := &task.Attempts[attIdx].UncertainOps[opIdx]
	op.Outcome = outcome
	if notes != "" {
		op.Notes = notes
	}
	op.ResolvedAt = &resolvedAt
	task.UpdatedAt = now

	result := *op
	if err := s.writeTaskLocked(task); err != nil {
		return UncertainOperation{}, err
	}
	if err := s.appendEventLocked(projectID, taskID, "uncertain_op_resolved", actor, map[string]any{
		"attempt_id": string(attemptID),
		"op_id":      opID,
		"outcome":    string(outcome),
	}); err != nil {
		return UncertainOperation{}, err
	}
	return result, nil
}

// UpdateCIStatus updates only CIStatus (never mutating ExecutionStatus or AcceptanceStatus).
func (s *FileStore) UpdateCIStatus(projectID ProjectID, taskID TaskID, status CIStatus, actor string) (Task, error) {
	if err := projectID.Validate(); err != nil {
		return Task{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Task{}, err
	}
	if !status.Valid() {
		return Task{}, fmt.Errorf("%w: invalid CI status %q", ErrInvalidStatus, status)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.readTaskLocked(projectID, taskID)
	if err != nil {
		return Task{}, err
	}

	prev := task.CIStatus
	task.CIStatus = status
	if len(task.Attempts) > 0 {
		task.Attempts[len(task.Attempts)-1].CIStatus = status
	}
	task.UpdatedAt = s.now()

	if err := s.writeTaskLocked(task); err != nil {
		return Task{}, err
	}
	if err := s.appendEventLocked(projectID, taskID, "ci_status_updated", actor, map[string]any{
		"from": string(prev),
		"to":   string(status),
	}); err != nil {
		return Task{}, err
	}
	return s.readTaskLocked(projectID, taskID)
}

// UpdateAcceptanceStatus updates only AcceptanceStatus (never mutating ExecutionStatus or CIStatus).
func (s *FileStore) UpdateAcceptanceStatus(projectID ProjectID, taskID TaskID, status AcceptanceStatus, actor string) (Task, error) {
	if err := projectID.Validate(); err != nil {
		return Task{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Task{}, err
	}
	if !status.Valid() {
		return Task{}, fmt.Errorf("%w: invalid acceptance status %q", ErrInvalidStatus, status)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.readTaskLocked(projectID, taskID)
	if err != nil {
		return Task{}, err
	}

	prev := task.AcceptanceStatus
	task.AcceptanceStatus = status
	task.UpdatedAt = s.now()

	if err := s.writeTaskLocked(task); err != nil {
		return Task{}, err
	}
	if err := s.appendEventLocked(projectID, taskID, "acceptance_status_updated", actor, map[string]any{
		"from": string(prev),
		"to":   string(status),
	}); err != nil {
		return Task{}, err
	}
	return s.readTaskLocked(projectID, taskID)
}

// AttachArtifact validates and attaches a durable artifact metadata record to a task.
func (s *FileStore) AttachArtifact(projectID ProjectID, taskID TaskID, artifact Artifact, actor string) (Artifact, error) {
	if err := projectID.Validate(); err != nil {
		return Artifact{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Artifact{}, err
	}
	if err := artifact.Validate(); err != nil {
		return Artifact{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.readTaskLocked(projectID, taskID)
	if err != nil {
		return Artifact{}, err
	}
	for _, existing := range task.Artifacts {
		if existing.ID == artifact.ID {
			return Artifact{}, fmt.Errorf("%w: artifact %q already exists", ErrDuplicateRecord, artifact.ID)
		}
	}

	now := s.now()
	if artifact.CreatedAt.IsZero() {
		artifact.CreatedAt = now
	} else {
		artifact.CreatedAt = artifact.CreatedAt.UTC()
	}

	task.Artifacts = append(task.Artifacts, artifact)
	task.UpdatedAt = now

	if err := s.writeTaskLocked(task); err != nil {
		return Artifact{}, err
	}
	if err := s.appendEventLocked(projectID, taskID, "artifact_attached", actor, map[string]any{
		"artifact_id": string(artifact.ID),
		"kind":        artifact.Kind,
		"path":        artifact.Path,
		"sha256":      artifact.SHA256,
		"redacted":    artifact.Redacted,
	}); err != nil {
		return Artifact{}, err
	}
	return artifact, nil
}

// ListEvents reads the complete append-only audit log strictly for projectID.
func (s *FileStore) ListEvents(projectID ProjectID) ([]AuditEvent, error) {
	if err := projectID.Validate(); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.readEventsLocked(projectID)
}

// RecordAuditEvent appends an explicit audit entry to the project's append-only events.jsonl ledger.
func (s *FileStore) RecordAuditEvent(projectID ProjectID, taskID TaskID, eventType, actor string, payload map[string]any) error {
	if err := projectID.Validate(); err != nil {
		return err
	}
	if taskID != "" {
		if err := taskID.Validate(); err != nil {
			return err
		}
	}
	if strings.TrimSpace(eventType) == "" {
		return fmt.Errorf("%w: event type must not be empty", ErrInvalidRecord)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.appendEventLocked(projectID, taskID, eventType, actor, payload)
}

// AcquireLease acquires a durable execution lease and records the event in the project's audit log.
func (s *FileStore) AcquireLease(projectID ProjectID, taskID TaskID, owner string, ttl time.Duration) (Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	lease, err := s.leases.AcquireLease(projectID, taskID, owner, ttl)
	if err != nil {
		return Lease{}, err
	}
	if err := s.appendEventLocked(projectID, taskID, "lease_acquired", owner, map[string]any{
		"expires_at": lease.ExpiresAt.Format(time.RFC3339Nano),
	}); err != nil {
		return Lease{}, err
	}
	return lease, nil
}

// RenewLease extends an active durable lease and records the heartbeat in the project's audit log.
func (s *FileStore) RenewLease(projectID ProjectID, taskID TaskID, token string, ttl time.Duration) (Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	lease, err := s.leases.RenewLease(projectID, taskID, token, ttl)
	if err != nil {
		return Lease{}, err
	}
	if err := s.appendEventLocked(projectID, taskID, "lease_renewed", lease.Owner, map[string]any{
		"expires_at": lease.ExpiresAt.Format(time.RFC3339Nano),
	}); err != nil {
		return Lease{}, err
	}
	return lease, nil
}

// ReleaseLease releases an active durable lease and records the release in the project's audit log.
func (s *FileStore) ReleaseLease(projectID ProjectID, taskID TaskID, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	lease, inspectErr := s.leases.InspectLease(projectID, taskID)
	if err := s.leases.ReleaseLease(projectID, taskID, token); err != nil {
		return err
	}
	owner := ""
	if inspectErr == nil {
		owner = lease.Owner
	}
	return s.appendEventLocked(projectID, taskID, "lease_released", owner, nil)
}

// InspectLease returns the persisted lease record for (projectID, taskID).
func (s *FileStore) InspectLease(projectID ProjectID, taskID TaskID) (Lease, error) {
	return s.leases.InspectLease(projectID, taskID)
}

// IsLeaseActive reports whether (projectID, taskID) currently has an unexpired lease.
func (s *FileStore) IsLeaseActive(projectID ProjectID, taskID TaskID) (bool, error) {
	return s.leases.IsLeaseActive(projectID, taskID)
}

func (s *FileStore) taskFilePath(projectID ProjectID, taskID TaskID) (string, error) {
	return projectSubpath(s.rootDir, projectID, "tasks", string(taskID)+".json")
}

func (s *FileStore) eventsFilePath(projectID ProjectID) (string, error) {
	return projectSubpath(s.rootDir, projectID, "events.jsonl")
}

func (s *FileStore) readTaskLocked(projectID ProjectID, taskID TaskID) (Task, error) {
	taskPath, err := s.taskFilePath(projectID, taskID)
	if err != nil {
		return Task{}, err
	}
	raw, err := os.ReadFile(taskPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Task{}, fmt.Errorf("%w: %s/%s", ErrTaskNotFound, projectID, taskID)
		}
		return Task{}, fmt.Errorf("state: read task: %w", err)
	}
	var task Task
	if err := json.Unmarshal(raw, &task); err != nil {
		return Task{}, fmt.Errorf("state: decode task %s/%s: %w", projectID, taskID, err)
	}
	if task.ProjectID != projectID || task.ID != taskID {
		return Task{}, fmt.Errorf("state: integrity mismatch in task snapshot %s/%s", projectID, taskID)
	}
	return task, nil
}

func (s *FileStore) writeTaskLocked(task Task) error {
	taskPath, err := s.taskFilePath(task.ProjectID, task.ID)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(task, "", "  ")
	if err != nil {
		return fmt.Errorf("state: marshal task: %w", err)
	}
	raw = append(raw, '\n')
	if err := writeFileAtomic(taskPath, raw, 0o600); err != nil {
		return fmt.Errorf("state: persist task %s/%s: %w", task.ProjectID, task.ID, err)
	}
	return nil
}

func (s *FileStore) appendEventLocked(projectID ProjectID, taskID TaskID, eventType, actor string, payload map[string]any) error {
	eventsPath, err := s.eventsFilePath(projectID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(eventsPath), 0o700); err != nil {
		return fmt.Errorf("state: create project dir: %w", err)
	}

	seq, ok := s.seqByPr[projectID]
	if !ok {
		existing, err := s.readEventsLocked(projectID)
		if err != nil {
			return err
		}
		if len(existing) > 0 {
			seq = existing[len(existing)-1].Seq
		}
	}
	seq++

	ev := AuditEvent{
		Seq:       seq,
		Timestamp: s.now(),
		ProjectID: projectID,
		TaskID:    taskID,
		Type:      eventType,
		Actor:     actor,
		Payload:   payload,
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("state: marshal audit event: %w", err)
	}
	line = append(line, '\n')

	f, err := os.OpenFile(eventsPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("state: open events.jsonl: %w", err)
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return fmt.Errorf("state: append events.jsonl: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("state: fsync events.jsonl: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("state: close events.jsonl: %w", err)
	}

	s.seqByPr[projectID] = seq
	return nil
}

func (s *FileStore) readEventsLocked(projectID ProjectID) ([]AuditEvent, error) {
	eventsPath, err := s.eventsFilePath(projectID)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(eventsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []AuditEvent{}, nil
		}
		return nil, fmt.Errorf("state: open events.jsonl: %w", err)
	}
	defer f.Close()

	var events []AuditEvent
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev AuditEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return nil, fmt.Errorf("state: decode events.jsonl: %w", err)
		}
		if ev.ProjectID != projectID {
			return nil, fmt.Errorf("state: cross-project audit event integrity violation in %s", projectID)
		}
		events = append(events, ev)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("state: scan events.jsonl: %w", err)
	}
	if events == nil {
		return []AuditEvent{}, nil
	}
	return events, nil
}

func findAttemptIndex(attempts []Attempt, id AttemptID) int {
	for i := range attempts {
		if attempts[i].ID == id {
			return i
		}
	}
	return -1
}
