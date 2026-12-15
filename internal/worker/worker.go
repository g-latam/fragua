package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
)

const (
	defaultWorkerOwner    = "local-worker"
	defaultCleanupTimeout = 30 * time.Second
)

// Config configures a bounded local Worker.
type Config struct {
	Owner       string
	Store       *state.FileStore
	Sandbox     sandbox.Runner
	ModelClient *model.GuardedClient
	Telemetry   *telemetry.Collector
	Budget      RunBudget
	ToolConfig  ToolConfig
	Clock       func() time.Time
	// StopGuard, when set (e.g., control.StopController.GuardStep), is checked before
	// starting an attempt, before every model step, and before every tool execution.
	StopGuard func(state.ProjectID, state.TaskID) error
}

// RunRequest specifies a single task execution run for Worker.Run.
type RunRequest struct {
	ProjectID       state.ProjectID
	TaskID          state.TaskID
	AttemptID       state.AttemptID
	WorkspaceRoot   string
	GuestWorkdir    string
	Model           string
	SystemPrompt    string
	Prompt          string
	MaxOutputTokens int
	Temperature     *float64
	Budget          *RunBudget
	BaseSHA         string
	DiffSHA         string
	HeadSHA         string
	TelemetryTaskID string
}

// RunResult summarizes the outcome, resource usage, and conversation trace of a Worker.Run.
type RunResult struct {
	ProjectID         state.ProjectID
	TaskID            state.TaskID
	AttemptID         state.AttemptID
	ExecutionStatus   state.ExecutionStatus
	FinalResponse     string
	Steps             int
	InputTokens       int
	OutputTokens      int
	TotalTokens       int
	TotalCostUSD      model.CostUSD
	ToolCallsExecuted int
	Duration          time.Duration
	Messages          []model.Message
}

// Worker orchestrates Fragua's bounded local coding-agent loop with concurrency=1,
// mandatory human plan approval gating, durable intent logging before side effects,
// strict tool allowlisting, sandbox isolation, and guaranteed cleanup.
type Worker struct {
	cfg Config

	mu   sync.Mutex
	busy bool
}

// New validates Config and constructs a Worker.
func New(cfg Config) (*Worker, error) {
	if cfg.Store == nil {
		return nil, errors.New("worker: state store must not be nil")
	}
	if cfg.Sandbox == nil {
		return nil, errors.New("worker: sandbox runner must not be nil")
	}
	if cfg.ModelClient == nil {
		return nil, errors.New("worker: guarded model client must not be nil")
	}
	if strings.TrimSpace(cfg.Owner) == "" {
		cfg.Owner = defaultWorkerOwner
	}
	cfg.Budget = cfg.Budget.WithDefaults()
	if err := cfg.Budget.Validate(); err != nil {
		return nil, err
	}
	if cfg.Clock == nil {
		cfg.Clock = func() time.Time { return time.Now().UTC() }
	}
	return &Worker{cfg: cfg}, nil
}

func (w *Worker) now() time.Time {
	return w.cfg.Clock().UTC()
}

// Run executes a single approved task through the bounded local worker loop.
func (w *Worker) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if err := req.ProjectID.Validate(); err != nil {
		return RunResult{}, err
	}
	if err := req.TaskID.Validate(); err != nil {
		return RunResult{}, err
	}
	if strings.TrimSpace(req.Model) == "" {
		return RunResult{}, fmt.Errorf("%w: model must not be empty", model.ErrInvalidRequest)
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return RunResult{}, fmt.Errorf("%w: prompt must not be empty", model.ErrInvalidRequest)
	}

	budget := w.cfg.Budget
	if req.Budget != nil {
		budget = req.Budget.WithDefaults()
		if err := budget.Validate(); err != nil {
			return RunResult{}, err
		}
	}

	// Enforce in-process concurrency=1 slot.
	w.mu.Lock()
	if w.busy {
		w.mu.Unlock()
		return RunResult{}, ErrWorkerBusy
	}
	w.busy = true
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.busy = false
		w.mu.Unlock()
	}()

	toolCfg := w.cfg.ToolConfig
	toolCfg.WorkspaceRoot = req.WorkspaceRoot
	toolCfg.Sandbox = w.cfg.Sandbox
	if strings.TrimSpace(req.GuestWorkdir) != "" {
		toolCfg.GuestWorkdir = req.GuestWorkdir
	}
	if toolCfg.MaxToolOutputBytes <= 0 || toolCfg.MaxToolOutputBytes > budget.MaxToolOutputBytes {
		toolCfg.MaxToolOutputBytes = budget.MaxToolOutputBytes
	}
	executor, err := NewToolExecutor(toolCfg)
	if err != nil {
		return RunResult{}, err
	}

	// 1. Acquire exclusive durable lease (concurrency=1 across durable state).
	lease, err := w.cfg.Store.AcquireLease(req.ProjectID, req.TaskID, w.cfg.Owner, budget.LeaseTTL)
	if err != nil {
		if errors.Is(err, state.ErrLeaseConflict) {
			return RunResult{}, fmt.Errorf("%w: %w", ErrWorkerBusy, err)
		}
		return RunResult{}, err
	}
	leaseToken := lease.Token
	defer func() {
		_ = w.cfg.Store.ReleaseLease(req.ProjectID, req.TaskID, leaseToken)
	}()

	// 2. Verify valid human plan approval BEFORE starting any attempt or touching the sandbox.
	approved, err := w.cfg.Store.HasValidPlanApproval(req.ProjectID, req.TaskID)
	if err != nil {
		return RunResult{}, err
	}
	if !approved {
		return RunResult{}, fmt.Errorf("%w: %w: task %s/%s lacks valid human plan approval", ErrPlanNotApproved, state.ErrApprovalRequired, req.ProjectID, req.TaskID)
	}

	// 2b. Fail closed if a durable stop latch is already active for this task.
	if w.cfg.StopGuard != nil {
		if stopErr := w.cfg.StopGuard(req.ProjectID, req.TaskID); stopErr != nil {
			return RunResult{}, stopErr
		}
	}

	// 3. Start durable attempt and prepare ephemeral sandbox.
	attemptID := req.AttemptID
	if attemptID == "" {
		task, getErr := w.cfg.Store.GetTask(req.ProjectID, req.TaskID)
		if getErr != nil {
			return RunResult{}, getErr
		}
		attemptID = state.AttemptID(fmt.Sprintf("attempt-%d", len(task.Attempts)+1))
	}

	attempt, err := w.cfg.Store.StartAttempt(req.ProjectID, req.TaskID, state.StartAttemptInput{
		AttemptID: attemptID,
		Actor:     w.cfg.Owner,
		BaseSHA:   req.BaseSHA,
		DiffSHA:   req.DiffSHA,
		HeadSHA:   req.HeadSHA,
	})
	if err != nil {
		if errors.Is(err, state.ErrApprovalRequired) {
			return RunResult{}, fmt.Errorf("%w: %w", ErrPlanNotApproved, err)
		}
		return RunResult{}, err
	}

	startTime := w.now()
	result := RunResult{
		ProjectID:       req.ProjectID,
		TaskID:          req.TaskID,
		AttemptID:       attempt.ID,
		ExecutionStatus: state.ExecutionRunning,
	}

	teleTaskID := req.TelemetryTaskID
	if strings.TrimSpace(teleTaskID) == "" {
		teleTaskID = string(req.TaskID)
	}
	w.ensureTelemetryTask(teleTaskID)

	finishAttempt := func(status state.ExecutionStatus, reason string, succeeded bool) error {
		result.ExecutionStatus = status
		result.Duration = w.now().Sub(startTime)
		w.recordTelemetryAttempt(teleTaskID, succeeded)
		_, transErr := w.cfg.Store.TransitionExecution(req.ProjectID, req.TaskID, status, reason, w.cfg.Owner)
		return transErr
	}

	if _, err := w.cfg.Sandbox.PrepareTask(ctx, sandbox.TaskPrepareRequest{
		TaskID:       string(req.TaskID),
		WorkspaceSrc: req.WorkspaceRoot,
	}); err != nil {
		targetStatus := state.ExecutionFailed
		if ctx.Err() != nil {
			targetStatus = state.ExecutionInterrupted
		}
		_ = finishAttempt(targetStatus, "sandbox prepare failed: "+err.Error(), false)
		return result, fmt.Errorf("worker: prepare sandbox: %w", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), defaultCleanupTimeout)
		defer cancel()
		_ = w.cfg.Sandbox.Cleanup(cleanupCtx, string(req.TaskID))
	}()

	// 4. Bounded agent loop (MaxSteps, MaxWallTime, MaxTotalTokens).
	loopCtx, cancelLoop := context.WithTimeout(ctx, budget.MaxWallTime)
	defer cancelLoop()

	checkWallTime := func() error {
		if err := budget.CheckWallTime(w.now().Sub(startTime)); err != nil {
			return err
		}
		if ctx.Err() == nil && errors.Is(loopCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w: wall time deadline %s exceeded", ErrBudgetTimeExceeded, budget.MaxWallTime)
		}
		return nil
	}

	messages := make([]model.Message, 0, 8)
	if strings.TrimSpace(req.SystemPrompt) != "" {
		messages = append(messages, model.Message{
			Role:    model.RoleSystem,
			Content: req.SystemPrompt,
		})
	}
	messages = append(messages, model.Message{
		Role:    model.RoleUser,
		Content: req.Prompt,
	})

	for step := 1; ; step++ {
		if w.cfg.StopGuard != nil {
			if stopErr := w.cfg.StopGuard(req.ProjectID, req.TaskID); stopErr != nil {
				_ = finishAttempt(state.ExecutionStopped, "stopped before step: "+stopErr.Error(), false)
				result.Messages = messages
				return result, stopErr
			}
		}
		if err := checkWallTime(); err != nil {
			_ = finishAttempt(state.ExecutionFailed, err.Error(), false)
			result.Messages = messages
			return result, err
		}
		if err := ctx.Err(); err != nil {
			_ = finishAttempt(state.ExecutionInterrupted, "context canceled before step: "+err.Error(), false)
			result.Messages = messages
			return result, err
		}
		if err := budget.CheckStep(step); err != nil {
			_ = finishAttempt(state.ExecutionFailed, err.Error(), false)
			result.Messages = messages
			return result, err
		}

		// Renew durable lease heartbeat on every loop iteration.
		renewed, err := w.cfg.Store.RenewLease(req.ProjectID, req.TaskID, leaseToken, budget.LeaseTTL)
		if err != nil {
			_ = finishAttempt(state.ExecutionInterrupted, "lease heartbeat failed: "+err.Error(), false)
			result.Messages = messages
			return result, fmt.Errorf("worker: renew lease: %w", err)
		}
		leaseToken = renewed.Token

		resp, err := w.cfg.ModelClient.Complete(loopCtx, model.Request{
			Model:           req.Model,
			Messages:        messages,
			Tools:           executor.Definitions(),
			MaxOutputTokens: req.MaxOutputTokens,
			Temperature:     req.Temperature,
			Metadata: map[string]string{
				"project_id": string(req.ProjectID),
				"task_id":    string(req.TaskID),
				"attempt_id": string(attempt.ID),
				"step":       strconv.Itoa(step),
			},
		})
		if err != nil {
			w.recordTelemetryModelCall(teleTaskID, 0, 0, 0, false)
			if wtErr := checkWallTime(); wtErr != nil && ctx.Err() == nil {
				_ = finishAttempt(state.ExecutionFailed, wtErr.Error(), false)
				result.Messages = messages
				return result, fmt.Errorf("%w: %w", ErrBudgetTimeExceeded, err)
			}
			if ctx.Err() != nil {
				_ = finishAttempt(state.ExecutionInterrupted, "model call interrupted: "+err.Error(), false)
				result.Messages = messages
				return result, ctx.Err()
			}
			if errors.Is(err, model.ErrInvalidToolCall) {
				wrapped := fmt.Errorf("%w: %w", ErrToolDisallowed, err)
				_ = finishAttempt(state.ExecutionFailed, wrapped.Error(), false)
				result.Messages = messages
				return result, wrapped
			}
			_ = finishAttempt(state.ExecutionFailed, "model call failed: "+err.Error(), false)
			result.Messages = messages
			return result, err
		}

		w.recordTelemetryModelCall(teleTaskID, resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Cost, true)

		result.Steps = step
		result.InputTokens += resp.Usage.InputTokens
		result.OutputTokens += resp.Usage.OutputTokens
		result.TotalTokens += resp.Usage.TotalTokens()
		result.TotalCostUSD += resp.Cost
		messages = append(messages, resp.AsMessage())

		if err := budget.CheckTokens(result.TotalTokens); err != nil {
			_ = finishAttempt(state.ExecutionFailed, err.Error(), false)
			result.Messages = messages
			return result, err
		}

		// Model completed with no pending tool calls.
		if resp.FinishReason == model.FinishStop || len(resp.ToolCalls) == 0 {
			if resp.FinishReason == model.FinishError || resp.FinishReason == model.FinishContentFilter {
				failErr := fmt.Errorf("worker: model terminated with finish_reason=%q", resp.FinishReason)
				_ = finishAttempt(state.ExecutionFailed, failErr.Error(), false)
				result.Messages = messages
				return result, failErr
			}

			result.FinalResponse = resp.Content
			result.Messages = messages
			if transErr := finishAttempt(state.ExecutionCompleted, "model completed bounded loop", true); transErr != nil {
				return result, fmt.Errorf("worker: transition to completed: %w", transErr)
			}
			return result, nil
		}

		// Execute tool calls sequentially with durable intent logging before side effects.
		for tcIdx, tc := range resp.ToolCalls {
			if w.cfg.StopGuard != nil {
				if stopErr := w.cfg.StopGuard(req.ProjectID, req.TaskID); stopErr != nil {
					_ = finishAttempt(state.ExecutionStopped, "stopped before tool call: "+stopErr.Error(), false)
					result.Messages = messages
					return result, stopErr
				}
			}
			if err := checkWallTime(); err != nil {
				_ = finishAttempt(state.ExecutionFailed, err.Error(), false)
				result.Messages = messages
				return result, err
			}
			if err := ctx.Err(); err != nil {
				_ = finishAttempt(state.ExecutionInterrupted, "context canceled before tool call: "+err.Error(), false)
				result.Messages = messages
				return result, err
			}

			// Re-validate tool call against allowlist & policy BEFORE recording intent or side effects.
			if err := executor.ValidateCall(tc); err != nil {
				_ = finishAttempt(state.ExecutionFailed, err.Error(), false)
				result.Messages = messages
				return result, err
			}

			var opID string
			if executor.IsSideEffecting(tc.Name) {
				opID = fmt.Sprintf("op-s%d-t%d", step, tcIdx+1)
				if _, recErr := w.cfg.Store.RecordUncertainOp(req.ProjectID, req.TaskID, attempt.ID, state.UncertainOperation{
					ID:      opID,
					Kind:    tc.Name,
					Intent:  formatToolIntent(tc),
					Outcome: state.OutcomeUnknown,
				}, w.cfg.Owner); recErr != nil {
					_ = finishAttempt(state.ExecutionFailed, "record uncertain op failed: "+recErr.Error(), false)
					result.Messages = messages
					return result, fmt.Errorf("worker: persist tool intent: %w", recErr)
				}
			}

			toolRes, execErr := executor.Execute(loopCtx, string(req.TaskID), tc)
			if execErr != nil {
				if errors.Is(execErr, ErrToolDisallowed) {
					if opID != "" {
						_, _ = w.cfg.Store.ResolveUncertainOp(
							req.ProjectID, req.TaskID, attempt.ID, opID,
							state.OutcomeConfirmedNotApplied, execErr.Error(), w.cfg.Owner,
						)
					}
					_ = finishAttempt(state.ExecutionFailed, execErr.Error(), false)
					result.Messages = messages
					return result, execErr
				}

				if isContextInterruption(ctx, loopCtx, execErr) {
					// CRITICAL: leave opID as OutcomeUnknown and mark ExecutionInterrupted (NEVER completed).
					_ = finishAttempt(state.ExecutionInterrupted, fmt.Sprintf("tool %q interrupted mid-flight: %v", tc.Name, execErr), false)
					result.Messages = messages
					if wtErr := checkWallTime(); wtErr != nil && ctx.Err() == nil {
						return result, fmt.Errorf("%w: %w", ErrBudgetTimeExceeded, execErr)
					}
					return result, execErr
				}

				if opID != "" && errors.Is(execErr, sandbox.ErrTaskNotPrepared) {
					_, _ = w.cfg.Store.ResolveUncertainOp(
						req.ProjectID, req.TaskID, attempt.ID, opID,
						state.OutcomeConfirmedNotApplied, execErr.Error(), w.cfg.Owner,
					)
					_ = finishAttempt(state.ExecutionFailed, execErr.Error(), false)
					result.Messages = messages
					return result, execErr
				}

				// Any other unexpected error during a side-effecting tool leaves outcome unknown -> interrupted.
				targetStatus := state.ExecutionFailed
				if opID != "" {
					targetStatus = state.ExecutionInterrupted
				}
				_ = finishAttempt(targetStatus, fmt.Sprintf("tool %q error: %v", tc.Name, execErr), false)
				result.Messages = messages
				return result, execErr
			}

			if opID != "" {
				outcome := state.OutcomeConfirmedApplied
				notes := "tool completed cleanly"
				if tc.Name == ToolWriteFile && !toolRes.OK {
					outcome = state.OutcomeConfirmedNotApplied
					notes = toolRes.Error
				} else if tc.Name == ToolRunCommand {
					notes = fmt.Sprintf("sandbox exec exited with code %d", toolRes.ExitCode)
				}
				if _, resErr := w.cfg.Store.ResolveUncertainOp(
					req.ProjectID, req.TaskID, attempt.ID, opID,
					outcome, notes, w.cfg.Owner,
				); resErr != nil {
					_ = finishAttempt(state.ExecutionInterrupted, "resolve uncertain op failed: "+resErr.Error(), false)
					result.Messages = messages
					return result, fmt.Errorf("worker: resolve uncertain op: %w", resErr)
				}
			}

			result.ToolCallsExecuted++
			messages = append(messages, model.Message{
				Role:       model.RoleTool,
				Name:       tc.Name,
				ToolCallID: tc.ID,
				Content:    toolRes.JSON(),
			})
		}
	}
}

func (w *Worker) ensureTelemetryTask(taskID string) {
	if w.cfg.Telemetry == nil {
		return
	}
	if _, ok := w.cfg.Telemetry.GetTask(taskID); ok {
		return
	}
	_ = w.cfg.Telemetry.UpsertTask(telemetry.TaskRecord{
		TaskID:         taskID,
		Category:       telemetry.CategoryFeature,
		BaselineSource: telemetry.BaselineEstimated,
	})
}

func (w *Worker) recordTelemetryModelCall(taskID string, inputTokens, outputTokens int, cost model.CostUSD, succeeded bool) {
	if w.cfg.Telemetry == nil {
		return
	}
	_ = w.cfg.Telemetry.RecordModelCall(taskID, inputTokens, outputTokens, cost, succeeded)
}

func (w *Worker) recordTelemetryAttempt(taskID string, succeeded bool) {
	if w.cfg.Telemetry == nil {
		return
	}
	_ = w.cfg.Telemetry.RecordAttempt(taskID, succeeded)
}

func isContextInterruption(parentCtx, loopCtx context.Context, err error) bool {
	return parentCtx.Err() != nil ||
		loopCtx.Err() != nil ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func formatToolIntent(tc model.ToolCall) string {
	switch tc.Name {
	case ToolWriteFile:
		var args writeFileArgs
		if err := json.Unmarshal(tc.Arguments, &args); err == nil {
			return fmt.Sprintf("write_file path=%s bytes=%d", args.Path, len(args.Content))
		}
	case ToolRunCommand:
		var args runCommandArgs
		if err := json.Unmarshal(tc.Arguments, &args); err == nil {
			argv := append([]string{args.Command}, args.Args...)
			return fmt.Sprintf("run_command argv=%q workdir=%q", strings.Join(argv, " "), args.Workdir)
		}
	}
	return fmt.Sprintf("tool=%s id=%s", tc.Name, tc.ID)
}
