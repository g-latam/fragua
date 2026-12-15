package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultExecTimeout = 300 * time.Second
	MaxExecTimeout     = 300 * time.Second
	DefaultGuestWork   = "/work"
)

var (
	// ErrSandboxBusy indicates the single-concurrency sandbox slot is already occupied.
	ErrSandboxBusy = errors.New("sandbox busy: concurrency limit 1 reached")

	// ErrTaskNotPrepared indicates Exec or Cleanup was called without a matching prepared task.
	ErrTaskNotPrepared = errors.New("sandbox task is not prepared")

	safeIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)
)

// CommandRequest describes a single host controller command invocation.
type CommandRequest struct {
	Name string
	Args []string
	Env  []string
	Dir  string
}

// CommandResult captures stdout, stderr, and exit code from a CommandExecutor.
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CommandExecutor abstracts command execution so LimaRunner can be thoroughly
// unit-tested without launching a real VM.
type CommandExecutor interface {
	Run(ctx context.Context, req CommandRequest) (CommandResult, error)
}

// OSCommandExecutor executes commands on the local host using os/exec.
type OSCommandExecutor struct{}

// Run executes req using exec.CommandContext with explicit isolated Env.
func (OSCommandExecutor) Run(ctx context.Context, req CommandRequest) (CommandResult, error) {
	cmd := exec.CommandContext(ctx, req.Name, req.Args...)
	cmd.Dir = req.Dir
	cmd.Env = req.Env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	res := CommandResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		return res, err
	}
	return res, nil
}

// TaskPrepareRequest configures ephemeral sandbox preparation for a task.
type TaskPrepareRequest struct {
	TaskID       string
	WorkspaceSrc string
	StagingDir   string
}

// PreparedTask reports the prepared sandbox state for a task.
type PreparedTask struct {
	TaskID          string
	StagingDir      string
	TransferSummary TransferSummary
}

// ExecRequest describes a bounded command execution inside the guest VM.
type ExecRequest struct {
	TaskID  string
	Workdir string
	Command []string
	Env     map[string]string
	Timeout time.Duration
}

// ExecResult contains the captured output and timing of a guest execution.
type ExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Duration time.Duration
}

// Runner defines the ephemeral task lifecycle contract for Fragua sandboxes.
type Runner interface {
	PrepareTask(ctx context.Context, req TaskPrepareRequest) (PreparedTask, error)
	Exec(ctx context.Context, req ExecRequest) (ExecResult, error)
	Stop(ctx context.Context) error
	Cleanup(ctx context.Context, taskID string) error
}

// LimaRunnerConfig configures a LimaRunner instance.
type LimaRunnerConfig struct {
	FactoryCtlPath string
	ManifestPath   string
	InstanceName   string
	LimaHome       string
	TransferLimits TransferLimits
	Executor       CommandExecutor
	DefaultTimeout time.Duration
}

// LimaRunner implements Runner on top of infra/lima/factoryctl with
// concurrency=1 enforcement, static manifest validation, credential isolation,
// bounded timeouts, and automatic cleanup on error.
type LimaRunner struct {
	cfg LimaRunnerConfig

	mu             sync.Mutex
	activeTaskID   string
	execInFlight   bool
	autoStagingDir string
}

var _ Runner = (*LimaRunner)(nil)

// NewLimaRunner validates configuration invariants and returns a LimaRunner.
func NewLimaRunner(cfg LimaRunnerConfig) (*LimaRunner, error) {
	if strings.TrimSpace(cfg.FactoryCtlPath) == "" {
		return nil, errors.New("factoryctl path must not be empty")
	}
	if strings.TrimSpace(cfg.ManifestPath) == "" {
		return nil, errors.New("manifest path must not be empty")
	}
	if cfg.InstanceName == "" {
		cfg.InstanceName = "fragua-sandbox"
	}
	if !safeIDPattern.MatchString(cfg.InstanceName) {
		return nil, fmt.Errorf("invalid Lima instance name %q", cfg.InstanceName)
	}
	if err := validateIsolatedLimaHome(cfg.LimaHome); err != nil {
		return nil, err
	}
	if cfg.Executor == nil {
		cfg.Executor = OSCommandExecutor{}
	}
	cfg.TransferLimits = cfg.TransferLimits.withDefaults()
	if cfg.DefaultTimeout <= 0 || cfg.DefaultTimeout > MaxExecTimeout {
		cfg.DefaultTimeout = DefaultExecTimeout
	}

	return &LimaRunner{cfg: cfg}, nil
}

// PrepareTask acquires the single-concurrency slot, validates the Lima manifest,
// optionally stages the workspace with safe transfer checks, and resets guest
// ephemeral state before execution. Any error cleans up partial state and
// releases the slot.
func (r *LimaRunner) PrepareTask(ctx context.Context, req TaskPrepareRequest) (PreparedTask, error) {
	if !safeIDPattern.MatchString(req.TaskID) {
		return PreparedTask{}, fmt.Errorf("invalid task ID %q", req.TaskID)
	}

	r.mu.Lock()
	if r.activeTaskID != "" {
		r.mu.Unlock()
		return PreparedTask{}, fmt.Errorf("%w: active task %q", ErrSandboxBusy, r.activeTaskID)
	}
	r.activeTaskID = req.TaskID
	r.mu.Unlock()

	var (
		createdStaging string
		result         = PreparedTask{TaskID: req.TaskID}
	)

	rollback := func() {
		if createdStaging != "" {
			_ = os.RemoveAll(createdStaging)
		}
		r.mu.Lock()
		if r.activeTaskID == req.TaskID {
			r.activeTaskID = ""
			r.autoStagingDir = ""
		}
		r.mu.Unlock()
	}

	if err := ValidateLimaManifestFile(r.cfg.ManifestPath); err != nil {
		rollback()
		return PreparedTask{}, fmt.Errorf("validate lima manifest: %w", err)
	}

	if req.WorkspaceSrc != "" {
		stagingDir := req.StagingDir
		if stagingDir == "" {
			tmpDir, err := os.MkdirTemp("", "fragua-stage-"+req.TaskID+"-*")
			if err != nil {
				rollback()
				return PreparedTask{}, fmt.Errorf("create staging dir: %w", err)
			}
			stagingDir = tmpDir
			createdStaging = tmpDir
		}

		summary, err := CopyWorkspaceSafe(req.WorkspaceSrc, stagingDir, r.cfg.TransferLimits)
		if err != nil {
			rollback()
			return PreparedTask{}, fmt.Errorf("stage workspace safely: %w", err)
		}
		result.StagingDir = stagingDir
		result.TransferSummary = summary
	}

	controllerEnv, err := r.baseControllerEnv("", 0)
	if err != nil {
		rollback()
		return PreparedTask{}, err
	}

	if _, err := r.cfg.Executor.Run(ctx, CommandRequest{
		Name: r.cfg.FactoryCtlPath,
		Args: []string{"validate"},
		Env:  controllerEnv,
	}); err != nil {
		rollback()
		return PreparedTask{}, fmt.Errorf("factoryctl validate: %w", err)
	}

	if _, err := r.cfg.Executor.Run(ctx, CommandRequest{
		Name: r.cfg.FactoryCtlPath,
		Args: []string{"reset-ephemeral"},
		Env:  controllerEnv,
	}); err != nil {
		rollback()
		return PreparedTask{}, fmt.Errorf("factoryctl reset-ephemeral: %w", err)
	}

	r.mu.Lock()
	r.autoStagingDir = createdStaging
	r.mu.Unlock()

	return result, nil
}

// Exec executes a bounded command inside the prepared ephemeral sandbox after
// filtering task environment variables through the credential boundary.
func (r *LimaRunner) Exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	if len(req.Command) == 0 {
		return ExecResult{}, errors.New("exec command must not be empty")
	}

	workdir, err := validateGuestWorkdir(req.Workdir)
	if err != nil {
		return ExecResult{}, err
	}

	sanitizedTaskEnv, err := SanitizeTaskEnv(req.Env)
	if err != nil {
		return ExecResult{}, err
	}

	r.mu.Lock()
	if r.activeTaskID == "" || r.activeTaskID != req.TaskID {
		r.mu.Unlock()
		return ExecResult{}, fmt.Errorf("%w: task %q", ErrTaskNotPrepared, req.TaskID)
	}
	if r.execInFlight {
		r.mu.Unlock()
		return ExecResult{}, fmt.Errorf("%w: execution already in progress for %q", ErrSandboxBusy, req.TaskID)
	}
	r.execInFlight = true
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		r.execInFlight = false
		r.mu.Unlock()
	}()

	timeout := req.Timeout
	if timeout <= 0 || timeout > MaxExecTimeout {
		timeout = r.cfg.DefaultTimeout
	}
	timeoutSec := int(timeout.Seconds())
	if timeoutSec < 1 {
		timeoutSec = 1
	}
	if timeoutSec > int(MaxExecTimeout.Seconds()) {
		timeoutSec = int(MaxExecTimeout.Seconds())
	}

	controllerEnv, err := r.baseControllerEnv(workdir, timeoutSec)
	if err != nil {
		return ExecResult{}, err
	}

	args := []string{"exec-task", "--"}
	if len(sanitizedTaskEnv) > 0 {
		args = append(args, "/usr/bin/env")
		args = append(args, sanitizedTaskEnv...)
	}
	args = append(args, req.Command...)

	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	cmdRes, runErr := r.cfg.Executor.Run(execCtx, CommandRequest{
		Name: r.cfg.FactoryCtlPath,
		Args: args,
		Env:  controllerEnv,
	})
	elapsed := time.Since(start)

	out := ExecResult{
		Stdout:   cmdRes.Stdout,
		Stderr:   cmdRes.Stderr,
		ExitCode: cmdRes.ExitCode,
		Duration: elapsed,
	}
	if runErr != nil {
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			return out, fmt.Errorf("sandbox exec timed out after %s: %w", timeout, context.DeadlineExceeded)
		}
		return out, runErr
	}
	return out, nil
}

// Stop stops the isolated Fragua Lima/VZ instance cleanly.
func (r *LimaRunner) Stop(ctx context.Context) error {
	controllerEnv, err := r.baseControllerEnv("", 0)
	if err != nil {
		return err
	}
	_, err = r.cfg.Executor.Run(ctx, CommandRequest{
		Name: r.cfg.FactoryCtlPath,
		Args: []string{"stop"},
		Env:  controllerEnv,
	})
	if err != nil {
		return fmt.Errorf("factoryctl stop: %w", err)
	}
	return nil
}

// Cleanup wipes guest ephemeral state, removes any auto-created staging
// directory, and releases the concurrency=1 task slot.
func (r *LimaRunner) Cleanup(ctx context.Context, taskID string) error {
	r.mu.Lock()
	if r.activeTaskID == "" {
		r.mu.Unlock()
		return nil
	}
	if taskID != "" && r.activeTaskID != taskID {
		r.mu.Unlock()
		return fmt.Errorf("%w: active task is %q, not %q", ErrTaskNotPrepared, r.activeTaskID, taskID)
	}
	if r.execInFlight {
		r.mu.Unlock()
		return fmt.Errorf("%w: cannot cleanup while execution is in progress", ErrSandboxBusy)
	}
	stagingToRemove := r.autoStagingDir
	r.mu.Unlock()

	var errs []error

	controllerEnv, envErr := r.baseControllerEnv("", 0)
	if envErr != nil {
		errs = append(errs, envErr)
	} else {
		if _, err := r.cfg.Executor.Run(ctx, CommandRequest{
			Name: r.cfg.FactoryCtlPath,
			Args: []string{"reset-ephemeral"},
			Env:  controllerEnv,
		}); err != nil {
			errs = append(errs, fmt.Errorf("factoryctl reset-ephemeral: %w", err))
		}
	}

	if stagingToRemove != "" {
		if err := os.RemoveAll(stagingToRemove); err != nil {
			errs = append(errs, fmt.Errorf("remove staging dir: %w", err))
		}
	}

	r.mu.Lock()
	r.activeTaskID = ""
	r.autoStagingDir = ""
	r.mu.Unlock()

	return errors.Join(errs...)
}

func (r *LimaRunner) baseControllerEnv(workdir string, timeoutSec int) ([]string, error) {
	controllerHome := filepath.Join(r.cfg.LimaHome, "_fragua_home")
	env := []string{
		"PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin",
		"HOME=" + controllerHome,
		"FRAGUA_LIMA_HOME=" + r.cfg.LimaHome,
		"FRAGUA_LIMA_INSTANCE=" + r.cfg.InstanceName,
		"FRAGUA_LIMA_TEMPLATE=" + r.cfg.ManifestPath,
	}
	if workdir != "" {
		env = append(env, "FRAGUA_WORKDIR="+workdir)
	}
	if timeoutSec > 0 {
		env = append(env, "FRAGUA_TIMEOUT_SEC="+strconv.Itoa(timeoutSec))
	}
	if err := ValidateNoCredentials(env); err != nil {
		return nil, err
	}
	return env, nil
}

func validateGuestWorkdir(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return DefaultGuestWork, nil
	}
	if strings.ContainsRune(raw, '\x00') || strings.Contains(raw, `\`) {
		return "", fmt.Errorf("invalid guest workdir %q", raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("guest workdir traversal rejected: %q", raw)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned != DefaultGuestWork && !strings.HasPrefix(cleaned, DefaultGuestWork+"/") {
		return "", fmt.Errorf("guest workdir must stay inside %s, got %q", DefaultGuestWork, raw)
	}
	return cleaned, nil
}

func validateIsolatedLimaHome(limaHome string) error {
	trimmed := strings.TrimSpace(limaHome)
	if trimmed == "" {
		return errors.New("LimaHome must not be empty")
	}
	cleaned := filepath.Clean(trimmed)
	lower := strings.ToLower(cleaned)
	if strings.Contains(lower, ".docker") || strings.Contains(lower, "/docker") || strings.Contains(lower, "/utm") {
		return fmt.Errorf("LimaHome must not overlap Docker or UTM paths: %q", limaHome)
	}
	if userHome, err := os.UserHomeDir(); err == nil && userHome != "" {
		cleanHome := filepath.Clean(userHome)
		if cleaned == cleanHome || cleaned == filepath.Join(cleanHome, ".lima") {
			return fmt.Errorf("LimaHome must be isolated from shared user directory %q", cleaned)
		}
	}
	return nil
}
