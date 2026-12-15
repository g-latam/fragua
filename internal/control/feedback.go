package control

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/g-latam/fragua/internal/state"
)

const (
	// MaxCorrectionRounds caps human correction cycles per task (per SMA-158 quality threshold).
	MaxCorrectionRounds = 2
)

// Sentinel errors returned across feedback control and local stop / process-tree control.
var (
	// ErrCorrectionLimitExceeded indicates a task has already exhausted MaxCorrectionRounds.
	ErrCorrectionLimitExceeded = errors.New("control: correction round limit exceeded")

	// ErrHumanFeedbackRequired indicates a non-human actor attempted to submit correction feedback.
	ErrHumanFeedbackRequired = errors.New("control: human actor required to submit feedback")

	// ErrTaskStopped indicates an operation was rejected because the task is stopped.
	ErrTaskStopped = errors.New("control: task is stopped")

	// ErrStopFailed indicates local stop could not confirm process-tree or sandbox termination.
	ErrStopFailed = errors.New("control: failed to confirm task stop")

	// ErrInvalidFeedback indicates malformed or incomplete feedback input.
	ErrInvalidFeedback = errors.New("control: invalid feedback request")

	// ErrInvalidTaskState indicates the task's current lifecycle or acceptance state forbids the operation.
	ErrInvalidTaskState = errors.New("control: invalid task state")
)

// FeedbackRequest carries an explicit human correction request for a task.
type FeedbackRequest struct {
	Actor              string          `json:"actor"`
	ActorType          state.ActorType `json:"actor_type"`
	Comment            string          `json:"comment"`
	UpdatedPlanSummary string          `json:"updated_plan_summary,omitempty"`
}

// FeedbackResult summarizes a durably recorded human correction round.
type FeedbackResult struct {
	ProjectID            state.ProjectID        `json:"project_id"`
	TaskID               state.TaskID           `json:"task_id"`
	CorrectionRound      int                    `json:"correction_round"`
	RemainingRounds      int                    `json:"remaining_rounds"`
	PlanRevision         state.PlanRevision     `json:"plan_revision"`
	AcceptanceStatus     state.AcceptanceStatus `json:"acceptance_status"`
	PreviousPlanApproved bool                   `json:"previous_plan_approved"`
	PlanApprovalValid    bool                   `json:"plan_approval_valid"`
}

// FeedbackOption configures a FeedbackController.
type FeedbackOption func(*FeedbackController)

// WithFeedbackClock injects a deterministic clock for plan revision timestamps.
func WithFeedbackClock(fn func() time.Time) FeedbackOption {
	return func(c *FeedbackController) {
		if fn != nil {
			c.clock = fn
		}
	}
}

// WithMaxCorrectionRounds overrides the correction round cap when limit > 0.
func WithMaxCorrectionRounds(limit int) FeedbackOption {
	return func(c *FeedbackController) {
		if limit > 0 {
			c.maxRounds = limit
		}
	}
}

// WithStopGuard wires a durable stop-latch check (e.g., StopController.GuardStep)
// into FeedbackController so stopped tasks never accept new feedback.
func WithStopGuard(fn func(state.ProjectID, state.TaskID) error) FeedbackOption {
	return func(c *FeedbackController) {
		c.stopGuard = fn
	}
}

// FeedbackController enforces human-only correction rounds bounded by MaxCorrectionRounds
// against durable FileStore state, invalidating prior plan approvals on each revision.
type FeedbackController struct {
	mu        sync.Mutex
	store     *state.FileStore
	maxRounds int
	clock     func() time.Time
	stopGuard func(state.ProjectID, state.TaskID) error
}

// NewFeedbackController constructs a FeedbackController backed by store.
func NewFeedbackController(store *state.FileStore, opts ...FeedbackOption) (*FeedbackController, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: durable state store must not be nil", ErrInvalidFeedback)
	}
	fc := &FeedbackController{
		store:     store,
		maxRounds: MaxCorrectionRounds,
		clock:     func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(fc)
		}
	}
	return fc, nil
}

// CorrectionRounds returns the durable number of approved correction rounds recorded for (projectID, taskID).
func (c *FeedbackController) CorrectionRounds(projectID state.ProjectID, taskID state.TaskID) (int, error) {
	if err := projectID.Validate(); err != nil {
		return 0, err
	}
	if err := taskID.Validate(); err != nil {
		return 0, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	return c.countRoundsLocked(projectID, taskID)
}

// SubmitFeedback validates human authority, task state, and durable correction round limits,
// records a new PlanRevision incorporating the feedback (invalidating any prior plan approval),
// transitions acceptance status to changes_requested, and appends a durable feedback_approved event.
func (c *FeedbackController) SubmitFeedback(projectID state.ProjectID, taskID state.TaskID, req FeedbackRequest) (FeedbackResult, error) {
	if err := projectID.Validate(); err != nil {
		return FeedbackResult{}, err
	}
	if err := taskID.Validate(); err != nil {
		return FeedbackResult{}, err
	}

	actor := strings.TrimSpace(req.Actor)
	comment := strings.TrimSpace(req.Comment)

	// Strictly enforce human-only feedback authority before any state mutation.
	if req.ActorType != state.ActorHuman {
		auditActor := actor
		if auditActor == "" {
			auditActor = string(req.ActorType)
		}
		_ = c.store.RecordAuditEvent(projectID, taskID, "feedback_rejected_non_human", auditActor, map[string]any{
			"actor_type": string(req.ActorType),
			"reason":     "only human actors may submit correction feedback",
		})
		return FeedbackResult{}, fmt.Errorf(
			"%w: %w: actor_type %q is forbidden from submitting feedback",
			ErrHumanFeedbackRequired,
			state.ErrSelfApprovalForbidden,
			req.ActorType,
		)
	}

	if actor == "" {
		return FeedbackResult{}, fmt.Errorf("%w: actor must not be empty", ErrInvalidFeedback)
	}
	if comment == "" {
		return FeedbackResult{}, fmt.Errorf("%w: comment must not be empty", ErrInvalidFeedback)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.stopGuard != nil {
		if err := c.stopGuard(projectID, taskID); err != nil {
			return FeedbackResult{}, err
		}
	}

	task, err := c.store.GetTask(projectID, taskID)
	if err != nil {
		return FeedbackResult{}, err
	}

	switch task.ExecutionStatus {
	case state.ExecutionStopped:
		return FeedbackResult{}, fmt.Errorf("%w: %w: task %s/%s is stopped", ErrTaskStopped, ErrInvalidTaskState, projectID, taskID)
	case state.ExecutionCompleted:
		return FeedbackResult{}, fmt.Errorf("%w: task %s/%s is already completed", ErrInvalidTaskState, projectID, taskID)
	case state.ExecutionRunning:
		return FeedbackResult{}, fmt.Errorf("%w: task %s/%s is currently running", ErrInvalidTaskState, projectID, taskID)
	}
	if task.AcceptanceStatus == state.AcceptanceAccepted {
		return FeedbackResult{}, fmt.Errorf("%w: task %s/%s is already accepted", ErrInvalidTaskState, projectID, taskID)
	}

	priorRounds, err := c.countRoundsLocked(projectID, taskID)
	if err != nil {
		return FeedbackResult{}, err
	}
	if priorRounds >= c.maxRounds {
		_ = c.store.RecordAuditEvent(projectID, taskID, "feedback_rejected_limit_exceeded", actor, map[string]any{
			"prior_rounds": priorRounds,
			"max_rounds":   c.maxRounds,
			"actor_type":   string(req.ActorType),
		})
		return FeedbackResult{}, fmt.Errorf(
			"%w: task %s/%s already reached %d/%d correction rounds",
			ErrCorrectionLimitExceeded,
			projectID,
			taskID,
			priorRounds,
			c.maxRounds,
		)
	}

	nextRound := priorRounds + 1
	previousApproved := task.HasValidPlanApproval()

	var prevSummary, prevHash string
	if prevPlan, ok := task.CurrentPlan(); ok {
		prevSummary = prevPlan.Summary
		prevHash = prevPlan.ContentHash
	}

	nextVersion := task.CurrentPlanVersion + 1
	summary := strings.TrimSpace(req.UpdatedPlanSummary)
	if summary == "" {
		if prevSummary != "" {
			summary = fmt.Sprintf("%s\n[Human Feedback Round %d by %s]: %s", prevSummary, nextRound, actor, comment)
		} else {
			summary = fmt.Sprintf("[Human Feedback Round %d by %s]: %s", nextRound, actor, comment)
		}
	}

	canonicalPayload := fmt.Sprintf(
		"project=%s|task=%s|version=%d|round=%d|prev_hash=%s|actor=%s|summary=%s|comment=%s",
		projectID, taskID, nextVersion, nextRound, prevHash, actor, summary, comment,
	)
	contentHash := state.ComputeSHA256([]byte(canonicalPayload))

	rev, err := c.store.RecordPlan(projectID, taskID, state.PlanRevision{
		Version:     nextVersion,
		Summary:     summary,
		ContentHash: contentHash,
		CreatedAt:   c.clock().UTC(),
	}, actor)
	if err != nil {
		return FeedbackResult{}, fmt.Errorf("control: record feedback plan revision: %w", err)
	}

	if _, err := c.store.UpdateAcceptanceStatus(projectID, taskID, state.AcceptanceChangesRequested, actor); err != nil {
		return FeedbackResult{}, fmt.Errorf("control: update acceptance status: %w", err)
	}

	if err := c.store.RecordAuditEvent(projectID, taskID, "feedback_approved", actor, map[string]any{
		"round":                  nextRound,
		"max_rounds":             c.maxRounds,
		"actor_type":             string(req.ActorType),
		"comment":                comment,
		"plan_version":           rev.Version,
		"plan_hash":              rev.ContentHash,
		"previous_plan_approved": previousApproved,
		"acceptance_status":      string(state.AcceptanceChangesRequested),
	}); err != nil {
		return FeedbackResult{}, fmt.Errorf("control: record feedback_approved event: %w", err)
	}

	updatedTask, err := c.store.GetTask(projectID, taskID)
	if err != nil {
		return FeedbackResult{}, err
	}

	return FeedbackResult{
		ProjectID:            projectID,
		TaskID:               taskID,
		CorrectionRound:      nextRound,
		RemainingRounds:      c.maxRounds - nextRound,
		PlanRevision:         rev,
		AcceptanceStatus:     updatedTask.AcceptanceStatus,
		PreviousPlanApproved: previousApproved,
		PlanApprovalValid:    updatedTask.HasValidPlanApproval(),
	}, nil
}

func (c *FeedbackController) countRoundsLocked(projectID state.ProjectID, taskID state.TaskID) (int, error) {
	events, err := c.store.ListEvents(projectID)
	if err != nil {
		return 0, fmt.Errorf("control: read audit events for correction rounds: %w", err)
	}
	count := 0
	for _, ev := range events {
		if ev.TaskID != taskID {
			continue
		}
		if ev.Type == "feedback_approved" || ev.Type == "feedback_submitted" {
			count++
		}
	}
	return count, nil
}
