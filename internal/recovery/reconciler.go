package recovery

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
)

const (
	reconcilerActor = "recovery-reconciler"

	// LocalHostAvailabilityNote explicitly documents Fragua's self-hosted availability boundary.
	LocalHostAvailabilityNote = "Local self-hosted execution is unavailable while the host is suspended or powered off; active tasks pause until host wake and durable reconciliation."
)

// Sentinel errors returned by recovery reconciliation and pre-resume verification.
var (
	ErrInvalidReconciler       = errors.New("recovery: invalid reconciler configuration or arguments")
	ErrResumeBlocked           = errors.New("recovery: resume blocked by reconciliation policy")
	ErrTaskStillActive         = errors.New("recovery: task already has an active healthy worker")
	ErrHumanEscalationRequired = errors.New("recovery: human reconciliation required before resume")
)

// ProcessInspector abstracts local OS process liveness checks and orphan termination
// so host suspend, crash, and orphan-process scenarios can be deterministically tested.
type ProcessInspector interface {
	IsProcessAlive(ctx context.Context, pid int) (bool, error)
	TerminateProcess(ctx context.Context, pid int) error
}

// ReconcileAction classifies the deterministic outcome of reconciling a task after
// host suspension, worker crash, network disconnect, or reboot.
type ReconcileAction string

const (
	ActionNoop             ReconcileAction = "noop"
	ActionStillActive      ReconcileAction = "still_active"
	ActionSafeResume       ReconcileAction = "safe_resume"
	ActionEscalateHuman    ReconcileAction = "escalate_human"
	ActionQuarantineOrphan ReconcileAction = "quarantine_orphan"
)

// ReconcileOutcome summarizes the exact state transition, cleanup actions, safety blockers,
// and self-hosted availability disclosure produced by reconciling a task.
type ReconcileOutcome struct {
	ProjectID              state.ProjectID       `json:"project_id"`
	TaskID                 state.TaskID          `json:"task_id"`
	PreviousStatus         state.ExecutionStatus `json:"previous_status"`
	NewStatus              state.ExecutionStatus `json:"new_status"`
	Action                 ReconcileAction       `json:"action"`
	Reason                 string                `json:"reason"`
	OrphanTerminated       bool                  `json:"orphan_terminated"`
	SandboxCleaned         bool                  `json:"sandbox_cleaned"`
	UnresolvedUncertainOps []string              `json:"unresolved_uncertain_ops,omitempty"`
	HostAvailabilityNote   string                `json:"host_availability_note"`
}

// Reconciler reconciles durable task state, leases, checkpoints, local processes, and sandboxes
// after host suspension, worker crash, network disconnect, or process restart.
type Reconciler struct {
	mu          sync.Mutex
	store       *state.FileStore
	checkpoints *CheckpointStore
	sandbox     sandbox.Runner
	inspector   ProcessInspector
	clock       func() time.Time
}

// NewReconciler constructs a Reconciler wired to durable state, checkpoint storage,
// optional sandbox runner, optional process inspector, and injectable clock.
func NewReconciler(
	store *state.FileStore,
	checkpoints *CheckpointStore,
	sb sandbox.Runner,
	inspector ProcessInspector,
	clock func() time.Time,
) (*Reconciler, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: state store must not be nil", ErrInvalidReconciler)
	}
	if checkpoints == nil {
		return nil, fmt.Errorf("%w: checkpoint store must not be nil", ErrInvalidReconciler)
	}
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &Reconciler{
		store:       store,
		checkpoints: checkpoints,
		sandbox:     sb,
		inspector:   inspector,
		clock:       clock,
	}, nil
}

func (r *Reconciler) now() time.Time {
	return r.clock().UTC()
}

// ReconcileTask inspects durable state, lease, checkpoint, process liveness, and sandbox state
// for (projectID, taskID), applies fail-closed state reconciliation, and records a durable audit event.
func (r *Reconciler) ReconcileTask(
	ctx context.Context,
	projectID state.ProjectID,
	taskID state.TaskID,
	staleThreshold time.Duration,
) (ReconcileOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ReconcileOutcome{}, err
	}
	if err := projectID.Validate(); err != nil {
		return ReconcileOutcome{}, err
	}
	if err := taskID.Validate(); err != nil {
		return ReconcileOutcome{}, err
	}
	if staleThreshold <= 0 {
		return ReconcileOutcome{}, fmt.Errorf("%w: staleThreshold must be > 0", ErrInvalidReconciler)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	return r.reconcileTaskLocked(ctx, projectID, taskID, staleThreshold)
}

// ReconcileProject deterministically reconciles all tasks stored in projectID.
func (r *Reconciler) ReconcileProject(
	ctx context.Context,
	projectID state.ProjectID,
	staleThreshold time.Duration,
) ([]ReconcileOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := projectID.Validate(); err != nil {
		return nil, err
	}
	if staleThreshold <= 0 {
		return nil, fmt.Errorf("%w: staleThreshold must be > 0", ErrInvalidReconciler)
	}

	tasks, err := r.store.ListTasks(projectID)
	if err != nil {
		return nil, err
	}

	outcomes := make([]ReconcileOutcome, 0, len(tasks))
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return outcomes, err
		}
		outcome, err := r.ReconcileTask(ctx, projectID, task.ID, staleThreshold)
		if err != nil {
			return outcomes, err
		}
		outcomes = append(outcomes, outcome)
	}
	return outcomes, nil
}

// VerifyBeforeResume reconciles (projectID, taskID), enforces ActionSafeResume, confirms zero
// active leases and zero live orphans, verifies intact human plan approval, and atomically
// acquires a fresh durable lease for owner before allowing a new execution to start.
func (r *Reconciler) VerifyBeforeResume(
	ctx context.Context,
	projectID state.ProjectID,
	taskID state.TaskID,
	owner string,
	ttl time.Duration,
) (state.Lease, ReconcileOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return state.Lease{}, ReconcileOutcome{}, err
	}
	if err := projectID.Validate(); err != nil {
		return state.Lease{}, ReconcileOutcome{}, err
	}
	if err := taskID.Validate(); err != nil {
		return state.Lease{}, ReconcileOutcome{}, err
	}
	if strings.TrimSpace(owner) == "" {
		return state.Lease{}, ReconcileOutcome{}, fmt.Errorf("%w: owner must not be empty", ErrInvalidReconciler)
	}
	if ttl <= 0 {
		return state.Lease{}, ReconcileOutcome{}, fmt.Errorf("%w: ttl must be > 0", ErrInvalidReconciler)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	outcome, err := r.reconcileTaskLocked(ctx, projectID, taskID, ttl)
	if err != nil {
		return state.Lease{}, ReconcileOutcome{}, err
	}

	switch outcome.Action {
	case ActionSafeResume:
		// Eligible to proceed to strict pre-resume checks below.
	case ActionStillActive:
		return state.Lease{}, outcome, fmt.Errorf("%w: %s", ErrTaskStillActive, outcome.Reason)
	case ActionEscalateHuman:
		return state.Lease{}, outcome, fmt.Errorf("%w: %s", ErrHumanEscalationRequired, outcome.Reason)
	default:
		return state.Lease{}, outcome, fmt.Errorf("%w: action=%s (%s)", ErrResumeBlocked, outcome.Action, outcome.Reason)
	}

	leaseActive, err := r.store.IsLeaseActive(projectID, taskID)
	if err != nil {
		return state.Lease{}, outcome, err
	}
	if leaseActive {
		return state.Lease{}, outcome, fmt.Errorf("%w: active lease exists for %s/%s", ErrTaskStillActive, projectID, taskID)
	}

	cp, cpErr := r.checkpoints.LoadCheckpoint(projectID, taskID)
	if cpErr != nil && !errors.Is(cpErr, ErrCheckpointNotFound) {
		return state.Lease{}, outcome, cpErr
	}
	if cpErr == nil && cp.PID > 0 {
		if r.inspector == nil {
			return state.Lease{}, outcome, fmt.Errorf("%w: cannot verify PID %d without process inspector", ErrHumanEscalationRequired, cp.PID)
		}
		alive, err := r.inspector.IsProcessAlive(ctx, cp.PID)
		if err != nil {
			return state.Lease{}, outcome, fmt.Errorf("%w: inspect PID %d: %v", ErrHumanEscalationRequired, cp.PID, err)
		}
		if alive {
			return state.Lease{}, outcome, fmt.Errorf("%w: process PID %d is still alive", ErrResumeBlocked, cp.PID)
		}
	}

	approved, err := r.store.HasValidPlanApproval(projectID, taskID)
	if err != nil {
		return state.Lease{}, outcome, err
	}
	if !approved {
		return state.Lease{}, outcome, fmt.Errorf("%w: task %s/%s lacks valid human plan approval", state.ErrApprovalRequired, projectID, taskID)
	}

	lease, err := r.store.AcquireLease(projectID, taskID, owner, ttl)
	if err != nil {
		return state.Lease{}, outcome, err
	}

	if err := r.store.RecordAuditEvent(projectID, taskID, "recovery_resume_verified", owner, map[string]any{
		"lease_expires_at":       lease.ExpiresAt.Format(time.RFC3339Nano),
		"host_availability_note": LocalHostAvailabilityNote,
	}); err != nil {
		return state.Lease{}, outcome, err
	}

	return lease, outcome, nil
}

func (r *Reconciler) reconcileTaskLocked(
	ctx context.Context,
	projectID state.ProjectID,
	taskID state.TaskID,
	staleThreshold time.Duration,
) (ReconcileOutcome, error) {
	now := r.now()

	task, err := r.store.GetTask(projectID, taskID)
	if err != nil {
		return ReconcileOutcome{}, err
	}

	outcome := ReconcileOutcome{
		ProjectID:            projectID,
		TaskID:               taskID,
		PreviousStatus:       task.ExecutionStatus,
		NewStatus:            task.ExecutionStatus,
		HostAvailabilityNote: LocalHostAvailabilityNote,
	}

	if !isReconcilableStatus(task.ExecutionStatus) {
		cp, cpErr := r.checkpoints.LoadCheckpoint(projectID, taskID)
		hasCP := cpErr == nil
		if cpErr != nil && !errors.Is(cpErr, ErrCheckpointNotFound) {
			return ReconcileOutcome{}, cpErr
		}
		if unresolvedOps := collectUnresolvedUncertainOps(task, cp, hasCP); len(unresolvedOps) > 0 {
			outcome.UnresolvedUncertainOps = unresolvedOps
			outcome.Action = ActionEscalateHuman
			outcome.Reason = fmt.Sprintf("unresolved uncertain operations require human reconciliation: %s",
				strings.Join(unresolvedOps, ", "))
			if err := r.recordReconcileAudit(outcome); err != nil {
				return ReconcileOutcome{}, err
			}
			return outcome, nil
		}

		outcome.Action = ActionNoop
		outcome.Reason = fmt.Sprintf("task status %q does not require recovery reconciliation", task.ExecutionStatus)
		if err := r.recordReconcileAudit(outcome); err != nil {
			return ReconcileOutcome{}, err
		}
		return outcome, nil
	}

	lease, leaseErr := r.store.InspectLease(projectID, taskID)
	hasLease := leaseErr == nil
	if leaseErr != nil && !errors.Is(leaseErr, state.ErrLeaseNotFound) {
		return ReconcileOutcome{}, leaseErr
	}

	storeLeaseActive, err := r.store.IsLeaseActive(projectID, taskID)
	if err != nil {
		return ReconcileOutcome{}, err
	}
	leaseActive := hasLease && storeLeaseActive && lease.IsActiveAt(now)

	cp, cpErr := r.checkpoints.LoadCheckpoint(projectID, taskID)
	hasCP := cpErr == nil
	if cpErr != nil && !errors.Is(cpErr, ErrCheckpointNotFound) {
		return ReconcileOutcome{}, cpErr
	}

	// Inspect recorded process liveness once so both health checks and orphan handling stay consistent.
	var (
		processAlive         bool
		processInspectFailed bool
		processInspectReason string
	)
	if hasCP && cp.PID > 0 {
		if r.inspector == nil {
			processInspectFailed = true
			processInspectReason = fmt.Sprintf("cannot inspect checkpoint PID %d without process inspector", cp.PID)
		} else {
			alive, err := r.inspector.IsProcessAlive(ctx, cp.PID)
			if err != nil {
				processInspectFailed = true
				processInspectReason = fmt.Sprintf("inspect checkpoint PID %d failed: %v", cp.PID, err)
			} else {
				processAlive = alive
			}
		}
	}

	// Step 3: Healthy active worker check — prevents duplicate execution.
	if (task.ExecutionStatus == state.ExecutionRunning || task.ExecutionStatus == state.ExecutionPlanning) &&
		leaseActive &&
		hasCP &&
		!IsHeartbeatStale(cp, now, staleThreshold) &&
		!processInspectFailed &&
		(cp.PID == 0 || processAlive) &&
		leaseTokenMatches(lease.Token, cp.LeaseToken) {
		outcome.Action = ActionStillActive
		outcome.Reason = fmt.Sprintf("lease active until %s with fresh heartbeat at %s",
			lease.ExpiresAt.Format(time.RFC3339), cp.LastHeartbeatAt.Format(time.RFC3339))
		if err := r.recordReconcileAudit(outcome); err != nil {
			return ReconcileOutcome{}, err
		}
		return outcome, nil
	}

	// Step 4a: Orphan process containment when lease is no longer active.
	var (
		orphanStateUncertain = processInspectFailed
		orphanReason         = processInspectReason
		orphanTerminated     bool
	)
	if !processInspectFailed && processAlive && !leaseActive {
		if err := r.inspector.TerminateProcess(ctx, cp.PID); err != nil {
			orphanStateUncertain = true
			orphanReason = fmt.Sprintf("failed to terminate orphan PID %d after lease expiry: %v", cp.PID, err)
		} else {
			orphanTerminated = true
		}
	}
	outcome.OrphanTerminated = orphanTerminated

	// Step 4b: Sandbox cleanup (and stop on orphan termination or cleanup failure).
	var (
		sandboxCleaned       bool
		sandboxCleanupFailed bool
		sandboxReason        string
	)
	if r.sandbox != nil {
		if err := r.sandbox.Cleanup(ctx, string(taskID)); err != nil {
			sandboxCleanupFailed = true
			sandboxReason = fmt.Sprintf("sandbox cleanup failed: %v", err)
			_ = r.sandbox.Stop(ctx)
		} else if orphanTerminated {
			if err := r.sandbox.Stop(ctx); err != nil {
				sandboxCleanupFailed = true
				sandboxReason = fmt.Sprintf("sandbox stop after orphan termination failed: %v", err)
			} else {
				sandboxCleaned = true
			}
		} else {
			sandboxCleaned = true
		}
	}
	outcome.SandboxCleaned = sandboxCleaned

	// Step 4c: Transition active task out of running/planning into interrupted or unknown.
	// Never transitions any interrupted/unknown task to completed.
	if task.ExecutionStatus == state.ExecutionRunning || task.ExecutionStatus == state.ExecutionPlanning {
		target := state.ExecutionInterrupted
		transitionReason := "reconciled after lease expiry, heartbeat staleness, or host interruption"
		if orphanStateUncertain || sandboxCleanupFailed {
			target = state.ExecutionUnknown
			transitionReason = "reconciled into unknown due to uncertain orphan process or sandbox cleanup state"
		}
		updated, err := r.store.TransitionExecution(projectID, taskID, target, transitionReason, reconcilerActor)
		if err != nil {
			return ReconcileOutcome{}, err
		}
		task = updated
		outcome.NewStatus = updated.ExecutionStatus
	}

	// Step 4d: Detect any unresolved side-effecting uncertain operations.
	unresolvedOps := collectUnresolvedUncertainOps(task, cp, hasCP)
	outcome.UnresolvedUncertainOps = unresolvedOps

	// Step 4e: Determine final fail-closed ReconcileAction.
	switch {
	case orphanStateUncertain:
		outcome.Action = ActionEscalateHuman
		outcome.Reason = orphanReason
	case sandboxCleanupFailed:
		outcome.Action = ActionEscalateHuman
		outcome.Reason = sandboxReason
	case leaseActive:
		outcome.Action = ActionEscalateHuman
		outcome.Reason = fmt.Sprintf("lease remains active until %s while worker heartbeat or status is unhealthy",
			lease.ExpiresAt.Format(time.RFC3339))
	case len(unresolvedOps) > 0:
		outcome.Action = ActionEscalateHuman
		outcome.Reason = fmt.Sprintf("unresolved uncertain operations require human reconciliation: %s",
			strings.Join(unresolvedOps, ", "))
	case task.ExecutionStatus == state.ExecutionUnknown:
		outcome.Action = ActionEscalateHuman
		outcome.Reason = "task execution status is unknown and requires human verification before resume"
	case orphanTerminated:
		outcome.Action = ActionQuarantineOrphan
		outcome.Reason = fmt.Sprintf("orphan PID %d terminated and sandbox quarantined after lease expiry", cp.PID)
	case !task.HasValidPlanApproval():
		outcome.Action = ActionEscalateHuman
		outcome.Reason = "valid human plan approval is missing or invalidated"
	default:
		outcome.Action = ActionSafeResume
		outcome.Reason = "lease expired cleanly with no live orphan, zero unresolved uncertain ops, and valid human plan approval"
	}

	if err := r.recordReconcileAudit(outcome); err != nil {
		return ReconcileOutcome{}, err
	}
	return outcome, nil
}

func (r *Reconciler) recordReconcileAudit(outcome ReconcileOutcome) error {
	payload := map[string]any{
		"previous_status":        string(outcome.PreviousStatus),
		"new_status":             string(outcome.NewStatus),
		"action":                 string(outcome.Action),
		"reason":                 outcome.Reason,
		"orphan_terminated":      outcome.OrphanTerminated,
		"sandbox_cleaned":        outcome.SandboxCleaned,
		"host_availability_note": outcome.HostAvailabilityNote,
	}
	if len(outcome.UnresolvedUncertainOps) > 0 {
		payload["unresolved_uncertain_ops"] = outcome.UnresolvedUncertainOps
	}
	return r.store.RecordAuditEvent(outcome.ProjectID, outcome.TaskID, "recovery_reconciled", reconcilerActor, payload)
}

func isReconcilableStatus(s state.ExecutionStatus) bool {
	switch s {
	case state.ExecutionRunning,
		state.ExecutionPlanning,
		state.ExecutionInterrupted,
		state.ExecutionUnknown:
		return true
	default:
		return false
	}
}

func leaseTokenMatches(leaseToken, checkpointToken string) bool {
	if checkpointToken == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(leaseToken), []byte(checkpointToken)) == 1
}

func collectUnresolvedUncertainOps(task state.Task, cp Checkpoint, hasCP bool) []string {
	unresolved := make(map[string]struct{})
	resolved := make(map[string]struct{})

	if len(task.Attempts) > 0 {
		last := task.Attempts[len(task.Attempts)-1]
		if last.HasUnresolvedUncertainOps() {
			for _, op := range last.UncertainOps {
				if op.Outcome == state.OutcomeUnknown {
					unresolved[op.ID] = struct{}{}
				} else {
					resolved[op.ID] = struct{}{}
				}
			}
		} else {
			for _, op := range last.UncertainOps {
				if op.Outcome != state.OutcomeUnknown {
					resolved[op.ID] = struct{}{}
				}
			}
		}
	}

	if hasCP && cp.PendingOpID != "" {
		if _, isResolved := resolved[cp.PendingOpID]; !isResolved {
			unresolved[cp.PendingOpID] = struct{}{}
		}
	}

	if len(unresolved) == 0 {
		return nil
	}
	out := make([]string, 0, len(unresolved))
	for id := range unresolved {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}
