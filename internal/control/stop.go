package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
)

const (
	defaultStopTimeout  = 5 * time.Second
	defaultGracePeriod  = 250 * time.Millisecond
	defaultPollInterval = 15 * time.Millisecond
	defaultKillTimeout  = 1 * time.Second
)

// KillReport summarizes the outcome of terminating a local child process tree.
type KillReport struct {
	RootPID        int           `json:"root_pid"`
	PGID           int           `json:"pgid,omitempty"`
	TermSent       bool          `json:"term_sent"`
	KillSent       bool          `json:"kill_sent"`
	AlreadyExited  bool          `json:"already_exited"`
	ConfirmedDead  bool          `json:"confirmed_dead"`
	Elapsed        time.Duration `json:"elapsed"`
	FailureDetails string        `json:"failure_details,omitempty"`
}

// ProcessTreeController terminates a local child process and all descendants in its process group.
type ProcessTreeController interface {
	KillProcessTree(ctx context.Context, rootPID int) (KillReport, error)
}

// ProcessTreeOption configures an OSProcessTreeController.
type ProcessTreeOption func(*OSProcessTreeController)

// WithGracePeriod sets how long OSProcessTreeController waits after SIGTERM before escalating to SIGKILL.
func WithGracePeriod(d time.Duration) ProcessTreeOption {
	return func(c *OSProcessTreeController) {
		if d > 0 {
			c.gracePeriod = d
		}
	}
}

// WithPollInterval sets how often OSProcessTreeController probes process group liveness.
func WithPollInterval(d time.Duration) ProcessTreeOption {
	return func(c *OSProcessTreeController) {
		if d > 0 {
			c.pollInterval = d
		}
	}
}

// WithKillTimeout sets how long OSProcessTreeController waits after SIGKILL to confirm termination.
func WithKillTimeout(d time.Duration) ProcessTreeOption {
	return func(c *OSProcessTreeController) {
		if d > 0 {
			c.killTimeout = d
		}
	}
}

// OSProcessTreeController terminates POSIX process groups using syscall.Kill(-pgid, SIGTERM/SIGKILL).
// Child processes must be spawned in their own process group (SysProcAttr{Setpgid: true}); it refuses
// to signal init (PID 1), the current process, or the caller's own process group.
type OSProcessTreeController struct {
	gracePeriod  time.Duration
	pollInterval time.Duration
	killTimeout  time.Duration
}

var _ ProcessTreeController = (*OSProcessTreeController)(nil)

// NewOSProcessTreeController constructs an OSProcessTreeController with safe defaults.
func NewOSProcessTreeController(opts ...ProcessTreeOption) *OSProcessTreeController {
	c := &OSProcessTreeController{
		gracePeriod:  defaultGracePeriod,
		pollInterval: defaultPollInterval,
		killTimeout:  defaultKillTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// KillProcessTree terminates rootPID's process group with SIGTERM followed by SIGKILL escalation
// if the group does not exit within GracePeriod.
func (c *OSProcessTreeController) KillProcessTree(ctx context.Context, rootPID int) (KillReport, error) {
	start := time.Now()
	report := KillReport{RootPID: rootPID}

	if rootPID <= 1 || rootPID == os.Getpid() {
		report.FailureDetails = fmt.Sprintf("refusing to terminate unsafe pid %d", rootPID)
		report.Elapsed = time.Since(start)
		return report, fmt.Errorf("%w: %s", ErrStopFailed, report.FailureDetails)
	}

	pgid, err := syscall.Getpgid(rootPID)
	if err != nil {
		if errors.Is(err, syscall.ESRCH) {
			report.AlreadyExited = true
			report.ConfirmedDead = true
			report.Elapsed = time.Since(start)
			return report, nil
		}
		report.FailureDetails = fmt.Sprintf("getpgid(%d): %v", rootPID, err)
		report.Elapsed = time.Since(start)
		return report, fmt.Errorf("%w: %s", ErrStopFailed, report.FailureDetails)
	}
	report.PGID = pgid

	selfPGID := syscall.Getpgrp()
	if pgid <= 1 || pgid == selfPGID {
		report.FailureDetails = fmt.Sprintf("refusing to signal caller or system process group %d", pgid)
		report.Elapsed = time.Since(start)
		return report, fmt.Errorf("%w: %s", ErrStopFailed, report.FailureDetails)
	}

	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			report.AlreadyExited = true
			report.ConfirmedDead = true
			report.Elapsed = time.Since(start)
			return report, nil
		}
		report.FailureDetails = fmt.Sprintf("SIGTERM pgid %d: %v", pgid, err)
		report.Elapsed = time.Since(start)
		return report, fmt.Errorf("%w: %s", ErrStopFailed, report.FailureDetails)
	}
	report.TermSent = true

	if c.waitForGroupExit(ctx, pgid, c.gracePeriod) {
		report.ConfirmedDead = true
		report.Elapsed = time.Since(start)
		return report, nil
	}

	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			report.ConfirmedDead = true
			report.Elapsed = time.Since(start)
			return report, nil
		}
		report.FailureDetails = fmt.Sprintf("SIGKILL pgid %d: %v", pgid, err)
		report.Elapsed = time.Since(start)
		return report, fmt.Errorf("%w: %s", ErrStopFailed, report.FailureDetails)
	}
	report.KillSent = true

	if c.waitForGroupExit(ctx, pgid, c.killTimeout) {
		report.ConfirmedDead = true
		report.Elapsed = time.Since(start)
		return report, nil
	}

	report.ConfirmedDead = false
	report.FailureDetails = fmt.Sprintf("process group %d still alive after SIGKILL", pgid)
	report.Elapsed = time.Since(start)
	return report, fmt.Errorf("%w: %s", ErrStopFailed, report.FailureDetails)
}

func (c *OSProcessTreeController) waitForGroupExit(ctx context.Context, pgid int, limit time.Duration) bool {
	if !processGroupAlive(pgid) {
		return true
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	ticker := time.NewTicker(c.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return !processGroupAlive(pgid)
		case <-deadline.C:
			return !processGroupAlive(pgid)
		case <-ticker.C:
			if !processGroupAlive(pgid) {
				return true
			}
		}
	}
}

func processGroupAlive(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	if err == nil {
		return true
	}
	return !errors.Is(err, syscall.ESRCH)
}

// StopLatch is the durable on-disk kill-switch record persisted for a stopped task.
type StopLatch struct {
	ProjectID   state.ProjectID `json:"project_id"`
	TaskID      state.TaskID    `json:"task_id"`
	AttemptID   state.AttemptID `json:"attempt_id,omitempty"`
	Actor       string          `json:"actor"`
	Reason      string          `json:"reason,omitempty"`
	RequestedAt time.Time       `json:"requested_at"`
	Confirmed   bool            `json:"confirmed"`
	ConfirmedAt *time.Time      `json:"confirmed_at,omitempty"`
	Failure     string          `json:"failure,omitempty"`
}

// StopControllerConfig configures a StopController.
type StopControllerConfig struct {
	Store       *state.FileStore
	LatchDir    string
	Sandbox     sandbox.Runner
	ProcessTree ProcessTreeController
	Clock       func() time.Time
	StopTimeout time.Duration
}

// StopRequest carries parameters for stopping a task locally.
type StopRequest struct {
	ProjectID  state.ProjectID           `json:"project_id"`
	TaskID     state.TaskID              `json:"task_id"`
	AttemptID  state.AttemptID           `json:"attempt_id,omitempty"`
	Actor      string                    `json:"actor"`
	Reason     string                    `json:"reason,omitempty"`
	RootPID    int                       `json:"root_pid,omitempty"`
	InFlightOp *state.UncertainOperation `json:"in_flight_op,omitempty"`
}

// StopReport records the exact local stop outcome, including confirmation status,
// any in-flight operations that may have completed before stop, and any explicit failure.
// ExternalReverted is always false because local cancellation never reverts external commits or PRs.
type StopReport struct {
	ProjectID               state.ProjectID            `json:"project_id"`
	TaskID                  state.TaskID               `json:"task_id"`
	AttemptID               state.AttemptID            `json:"attempt_id,omitempty"`
	StopLatchPersisted      bool                       `json:"stop_latch_persisted"`
	CancelInvoked           bool                       `json:"cancel_invoked"`
	ProcessKillReport       *KillReport                `json:"process_kill_report,omitempty"`
	SandboxStopped          bool                       `json:"sandbox_stopped"`
	ExecutionStatus         state.ExecutionStatus      `json:"execution_status"`
	ConfirmedStopped        bool                       `json:"confirmed_stopped"`
	ExternalReverted        bool                       `json:"external_reverted"`
	PotentiallyCompletedOps []state.UncertainOperation `json:"potentially_completed_ops,omitempty"`
	ExplicitFailure         string                     `json:"explicit_failure,omitempty"`
	StoppedAt               time.Time                  `json:"stopped_at"`
}

type taskKey struct {
	projectID state.ProjectID
	taskID    state.TaskID
}

type activeRun struct {
	attemptID state.AttemptID
	rootPID   int
	cancelFn  context.CancelFunc
}

// StopController implements Fragua's local kill-switch: durable stop latches,
// immediate context cancellation (working even when model APIs hang/are unreachable),
// child process-tree termination, sandbox shutdown, and explicit failure reporting.
type StopController struct {
	store       *state.FileStore
	latchDir    string
	sandbox     sandbox.Runner
	processTree ProcessTreeController
	clock       func() time.Time
	stopTimeout time.Duration

	mu         sync.Mutex
	activeRuns map[taskKey]activeRun
	latches    map[taskKey]bool
}

// NewStopController validates cfg and returns a StopController.
func NewStopController(cfg StopControllerConfig) (*StopController, error) {
	if cfg.Store == nil {
		return nil, errors.New("control: durable state store must not be nil")
	}

	var absLatchDir string
	if strings.TrimSpace(cfg.LatchDir) != "" {
		abs, err := filepath.Abs(cfg.LatchDir)
		if err != nil {
			return nil, fmt.Errorf("control: resolve latch dir: %w", err)
		}
		absLatchDir = abs
	}

	procTree := cfg.ProcessTree
	if procTree == nil {
		procTree = NewOSProcessTreeController()
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	stopTimeout := cfg.StopTimeout
	if stopTimeout <= 0 {
		stopTimeout = defaultStopTimeout
	}

	return &StopController{
		store:       cfg.Store,
		latchDir:    absLatchDir,
		sandbox:     cfg.Sandbox,
		processTree: procTree,
		clock:       clock,
		stopTimeout: stopTimeout,
		activeRuns:  make(map[taskKey]activeRun),
		latches:     make(map[taskKey]bool),
	}, nil
}

// RegisterActiveRun tracks an active task execution's cancel func and optional child root PID.
// If the task is already stopped, it invokes cancelFn immediately and returns ErrTaskStopped.
func (c *StopController) RegisterActiveRun(
	projectID state.ProjectID,
	taskID state.TaskID,
	attemptID state.AttemptID,
	rootPID int,
	cancelFn context.CancelFunc,
) error {
	if err := projectID.Validate(); err != nil {
		return err
	}
	if err := taskID.Validate(); err != nil {
		return err
	}
	if attemptID != "" {
		if err := attemptID.Validate(); err != nil {
			return err
		}
	}

	if err := c.GuardStep(projectID, taskID); err != nil {
		if cancelFn != nil {
			cancelFn()
		}
		return err
	}

	key := taskKey{projectID: projectID, taskID: taskID}
	c.mu.Lock()
	if c.latches[key] {
		c.mu.Unlock()
		if cancelFn != nil {
			cancelFn()
		}
		return fmt.Errorf("%w: %s/%s", ErrTaskStopped, projectID, taskID)
	}
	c.activeRuns[key] = activeRun{
		attemptID: attemptID,
		rootPID:   rootPID,
		cancelFn:  cancelFn,
	}
	c.mu.Unlock()
	return nil
}

// UpdateActivePID updates the tracked child root PID for an active task execution.
func (c *StopController) UpdateActivePID(projectID state.ProjectID, taskID state.TaskID, rootPID int) error {
	if err := projectID.Validate(); err != nil {
		return err
	}
	if err := taskID.Validate(); err != nil {
		return err
	}
	key := taskKey{projectID: projectID, taskID: taskID}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.latches[key] {
		return fmt.Errorf("%w: %s/%s", ErrTaskStopped, projectID, taskID)
	}
	if cur, ok := c.activeRuns[key]; ok {
		cur.rootPID = rootPID
		c.activeRuns[key] = cur
	}
	return nil
}

// UnregisterActiveRun removes the active run registration for (projectID, taskID).
func (c *StopController) UnregisterActiveRun(projectID state.ProjectID, taskID state.TaskID) {
	key := taskKey{projectID: projectID, taskID: taskID}
	c.mu.Lock()
	delete(c.activeRuns, key)
	c.mu.Unlock()
}

// GuardStep is a durable, fail-closed gate that must be checked before every new step or command.
// Once stop has been requested or confirmed for (projectID, taskID), GuardStep returns ErrTaskStopped
// across concurrent goroutines and process restarts.
func (c *StopController) GuardStep(projectID state.ProjectID, taskID state.TaskID) error {
	if err := projectID.Validate(); err != nil {
		return err
	}
	if err := taskID.Validate(); err != nil {
		return err
	}

	key := taskKey{projectID: projectID, taskID: taskID}

	c.mu.Lock()
	latched := c.latches[key]
	c.mu.Unlock()
	if latched {
		return fmt.Errorf("%w: durable stop latch active for %s/%s", ErrTaskStopped, projectID, taskID)
	}

	if c.latchDir != "" {
		exists, err := c.hasLatchFile(projectID, taskID)
		if err != nil {
			// Fail closed on unexpected latch storage errors.
			return fmt.Errorf("%w: inspect stop latch for %s/%s: %v", ErrTaskStopped, projectID, taskID, err)
		}
		if exists {
			c.markLatched(key)
			return fmt.Errorf("%w: durable stop latch present on disk for %s/%s", ErrTaskStopped, projectID, taskID)
		}
	}

	task, err := c.store.GetTask(projectID, taskID)
	if err != nil {
		if !errors.Is(err, state.ErrTaskNotFound) {
			return err
		}
	} else if task.ExecutionStatus == state.ExecutionStopped {
		c.markLatched(key)
		return fmt.Errorf("%w: task %s/%s is in stopped state", ErrTaskStopped, projectID, taskID)
	}

	if c.latchDir == "" {
		stoppedByEvent, err := c.hasActiveStopEvent(projectID, taskID)
		if err != nil {
			return fmt.Errorf("%w: inspect stop audit trail for %s/%s: %v", ErrTaskStopped, projectID, taskID, err)
		}
		if stoppedByEvent {
			c.markLatched(key)
			return fmt.Errorf("%w: durable stop event recorded for %s/%s", ErrTaskStopped, projectID, taskID)
		}
	}

	return nil
}

// StopTask executes Fragua's local kill-switch:
//  1. Immediately persists the durable stop latch on disk and in the audit log before any model/network wait.
//  2. Cancels the active run context immediately.
//  3. Terminates the child process tree (if registered/provided) and stops the sandbox.
//  4. Inspects and optionally records in-flight UncertainOperations so PotentiallyCompletedOps is explicit.
//  5. Transitions to stopped + task_stopped on full confirmation (ExternalReverted is ALWAYS false).
//  6. Transitions to unknown + stop_failed and returns ErrStopFailed if process-tree or sandbox stop fails.
func (c *StopController) StopTask(ctx context.Context, req StopRequest) (StopReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := req.ProjectID.Validate(); err != nil {
		return StopReport{}, err
	}
	if err := req.TaskID.Validate(); err != nil {
		return StopReport{}, err
	}
	if req.AttemptID != "" {
		if err := req.AttemptID.Validate(); err != nil {
			return StopReport{}, err
		}
	}

	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "operator"
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "local stop requested"
	}

	task, err := c.store.GetTask(req.ProjectID, req.TaskID)
	if err != nil {
		return StopReport{}, err
	}
	if task.ExecutionStatus == state.ExecutionCompleted {
		return StopReport{}, fmt.Errorf("%w: cannot stop already completed task %s/%s", ErrInvalidTaskState, req.ProjectID, req.TaskID)
	}

	key := taskKey{projectID: req.ProjectID, taskID: req.TaskID}
	requestedAt := c.clock().UTC()

	// 1. Immediately engage in-memory latch + persist durable stop latch BEFORE touching model/network.
	c.mu.Lock()
	c.latches[key] = true
	active, hasActive := c.activeRuns[key]
	delete(c.activeRuns, key)
	c.mu.Unlock()

	attemptID := req.AttemptID
	if attemptID == "" && hasActive {
		attemptID = active.attemptID
	}
	if attemptID == "" && len(task.Attempts) > 0 {
		attemptID = task.Attempts[len(task.Attempts)-1].ID
	}

	latch := StopLatch{
		ProjectID:   req.ProjectID,
		TaskID:      req.TaskID,
		AttemptID:   attemptID,
		Actor:       actor,
		Reason:      reason,
		RequestedAt: requestedAt,
		Confirmed:   false,
	}
	if c.latchDir != "" {
		if err := c.writeLatchFile(latch); err != nil {
			return StopReport{}, fmt.Errorf("control: persist durable stop latch: %w", err)
		}
	}
	if err := c.store.RecordAuditEvent(req.ProjectID, req.TaskID, "stop_requested", actor, map[string]any{
		"attempt_id": string(attemptID),
		"reason":     reason,
	}); err != nil {
		return StopReport{}, fmt.Errorf("control: record stop_requested audit event: %w", err)
	}

	report := StopReport{
		ProjectID:          req.ProjectID,
		TaskID:             req.TaskID,
		AttemptID:          attemptID,
		StopLatchPersisted: true,
		ExternalReverted:   false, // Explicit guarantee: local cancellation NEVER reverts external commits or PRs.
	}

	// 2. Immediately cancel active run context so hanging/unreachable model calls abort locally.
	if hasActive && active.cancelFn != nil {
		active.cancelFn()
		report.CancelInvoked = true
	}

	// 3. Terminate child process tree AND stop sandbox (attempt both even if one fails).
	rootPID := req.RootPID
	if rootPID <= 0 && hasActive {
		rootPID = active.rootPID
	}

	stopCtx, cancelStop := context.WithTimeout(ctx, c.stopTimeout)
	defer cancelStop()

	var (
		procErr    error
		sandboxErr error
		killRep    KillReport
	)
	if rootPID > 0 {
		killRep, procErr = c.processTree.KillProcessTree(stopCtx, rootPID)
		report.ProcessKillReport = &killRep
	}
	if c.sandbox != nil {
		sandboxErr = c.sandbox.Stop(stopCtx)
		report.SandboxStopped = (sandboxErr == nil)
	}

	// 4. Record optional in-flight uncertain op and collect all unresolved ops on the active attempt.
	if req.InFlightOp != nil && attemptID != "" {
		op := *req.InFlightOp
		if op.Outcome == "" {
			op.Outcome = state.OutcomeUnknown
		}
		if _, recErr := c.store.RecordUncertainOp(req.ProjectID, req.TaskID, attemptID, op, actor); recErr != nil && !errors.Is(recErr, state.ErrDuplicateRecord) {
			return report, fmt.Errorf("control: record in-flight uncertain operation: %w", recErr)
		}
	}

	task, err = c.store.GetTask(req.ProjectID, req.TaskID)
	if err != nil {
		return report, err
	}
	report.PotentiallyCompletedOps = unresolvedAttemptOps(task, attemptID)
	opIDs := uncertainOpIDs(report.PotentiallyCompletedOps)

	var failures []string
	if rootPID > 0 && (procErr != nil || !killRep.ConfirmedDead) {
		switch {
		case procErr != nil:
			failures = append(failures, fmt.Sprintf("process tree (pid %d): %v", rootPID, procErr))
		case killRep.FailureDetails != "":
			failures = append(failures, fmt.Sprintf("process tree (pid %d): %s", rootPID, killRep.FailureDetails))
		default:
			failures = append(failures, fmt.Sprintf("process tree (pid %d): termination not confirmed", rootPID))
		}
	}
	if c.sandbox != nil && sandboxErr != nil {
		failures = append(failures, fmt.Sprintf("sandbox stop: %v", sandboxErr))
	}

	stoppedAt := c.clock().UTC()
	report.StoppedAt = stoppedAt

	// 5. Confirmed stop path: both process-tree termination and sandbox stop succeeded.
	if len(failures) == 0 {
		if task.ExecutionStatus != state.ExecutionStopped {
			if state.CanTransitionExecution(task.ExecutionStatus, state.ExecutionStopped) {
				updated, transErr := c.store.TransitionExecution(req.ProjectID, req.TaskID, state.ExecutionStopped, reason, actor)
				if transErr != nil {
					failures = append(failures, fmt.Sprintf("transition to stopped: %v", transErr))
				} else {
					task = updated
				}
			} else {
				failures = append(failures, fmt.Sprintf("cannot transition task from %q to %q", task.ExecutionStatus, state.ExecutionStopped))
			}
		}
	}

	if len(failures) == 0 {
		report.ExecutionStatus = task.ExecutionStatus
		report.ConfirmedStopped = true
		report.ExternalReverted = false

		confirmedAt := stoppedAt
		latch.Confirmed = true
		latch.ConfirmedAt = &confirmedAt
		if c.latchDir != "" {
			if err := c.writeLatchFile(latch); err != nil {
				return report, fmt.Errorf("control: update confirmed stop latch: %w", err)
			}
		}
		if err := c.store.RecordAuditEvent(req.ProjectID, req.TaskID, "task_stopped", actor, map[string]any{
			"attempt_id":                 string(attemptID),
			"reason":                     reason,
			"confirmed_stopped":          true,
			"external_reverted":          false,
			"sandbox_stopped":            report.SandboxStopped,
			"potentially_completed_ops":  opIDs,
			"potentially_completed_size": len(opIDs),
		}); err != nil {
			return report, fmt.Errorf("control: record task_stopped audit event: %w", err)
		}
		return report, nil
	}

	// 6. Explicit failure path: NEVER silently pretend stop succeeded.
	explicitFailure := strings.Join(failures, "; ")
	if task.ExecutionStatus != state.ExecutionStopped &&
		task.ExecutionStatus != state.ExecutionUnknown &&
		state.CanTransitionExecution(task.ExecutionStatus, state.ExecutionUnknown) {
		if updated, transErr := c.store.TransitionExecution(
			req.ProjectID,
			req.TaskID,
			state.ExecutionUnknown,
			"stop failed: "+explicitFailure,
			actor,
		); transErr == nil {
			task = updated
		}
	}

	report.ExecutionStatus = task.ExecutionStatus
	report.ConfirmedStopped = false
	report.ExternalReverted = false
	report.ExplicitFailure = explicitFailure

	latch.Confirmed = false
	latch.Failure = explicitFailure
	if c.latchDir != "" {
		_ = c.writeLatchFile(latch)
	}

	_ = c.store.RecordAuditEvent(req.ProjectID, req.TaskID, "stop_failed", actor, map[string]any{
		"attempt_id":                string(attemptID),
		"reason":                    reason,
		"confirmed_stopped":         false,
		"external_reverted":         false,
		"explicit_failure":          explicitFailure,
		"sandbox_stopped":           report.SandboxStopped,
		"potentially_completed_ops": opIDs,
	})

	return report, fmt.Errorf("%w: %s", ErrStopFailed, explicitFailure)
}

func (c *StopController) markLatched(key taskKey) {
	c.mu.Lock()
	c.latches[key] = true
	c.mu.Unlock()
}

func (c *StopController) latchFilePath(projectID state.ProjectID, taskID state.TaskID) (string, error) {
	if err := projectID.Validate(); err != nil {
		return "", err
	}
	if err := taskID.Validate(); err != nil {
		return "", err
	}
	base := filepath.Join(c.latchDir, "projects", string(projectID), "stops")
	target := filepath.Clean(filepath.Join(base, string(taskID)+".json"))
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return "", fmt.Errorf("control: resolve latch path: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: latch path escapes project directory", state.ErrInvalidID)
	}
	return target, nil
}

func (c *StopController) hasLatchFile(projectID state.ProjectID, taskID state.TaskID) (bool, error) {
	p, err := c.latchFilePath(projectID, taskID)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (c *StopController) writeLatchFile(latch StopLatch) error {
	p, err := c.latchFilePath(latch.ProjectID, latch.TaskID)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(latch, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal stop latch: %w", err)
	}
	raw = append(raw, '\n')
	return writeFileAtomic(p, raw, 0o600)
}

func (c *StopController) hasActiveStopEvent(projectID state.ProjectID, taskID state.TaskID) (bool, error) {
	events, err := c.store.ListEvents(projectID)
	if err != nil {
		return false, err
	}
	stopped := false
	for _, ev := range events {
		if ev.TaskID != taskID {
			continue
		}
		switch ev.Type {
		case "stop_requested", "task_stopped", "stop_failed":
			stopped = true
		case "execution_transitioned":
			if to, ok := ev.Payload["to"].(string); ok && to == string(state.ExecutionQueued) {
				stopped = false
			}
		}
	}
	return stopped, nil
}

func unresolvedAttemptOps(task state.Task, attemptID state.AttemptID) []state.UncertainOperation {
	if len(task.Attempts) == 0 {
		return nil
	}
	idx := len(task.Attempts) - 1
	if attemptID != "" {
		for i := range task.Attempts {
			if task.Attempts[i].ID == attemptID {
				idx = i
				break
			}
		}
	}
	var out []state.UncertainOperation
	for _, op := range task.Attempts[idx].UncertainOps {
		if op.Outcome == state.OutcomeUnknown {
			out = append(out, op)
		}
	}
	return out
}

func uncertainOpIDs(ops []state.UncertainOperation) []string {
	if len(ops) == 0 {
		return []string{}
	}
	ids := make([]string, 0, len(ops))
	for _, op := range ops {
		ids = append(ids, op.ID)
	}
	return ids
}

func writeFileAtomic(targetPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("atomic rename: %w", err)
	}
	cleanup = false
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
