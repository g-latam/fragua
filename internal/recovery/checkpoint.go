package recovery

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/g-latam/fragua/internal/state"
)

// Sentinel errors returned by durable checkpoint persistence and validation.
var (
	ErrInvalidCheckpoint       = errors.New("recovery: invalid checkpoint")
	ErrCheckpointNotFound      = errors.New("recovery: checkpoint not found")
	ErrCheckpointTokenMismatch = errors.New("recovery: checkpoint lease token mismatch")
	ErrCheckpointIntegrity     = errors.New("recovery: checkpoint integrity mismatch")
)

// Checkpoint captures the latest durable execution watermark and heartbeat of a local worker
// for a single (ProjectID, TaskID) pair.
type Checkpoint struct {
	ProjectID       state.ProjectID `json:"project_id"`
	TaskID          state.TaskID    `json:"task_id"`
	AttemptID       state.AttemptID `json:"attempt_id,omitempty"`
	Step            int             `json:"step"`
	Owner           string          `json:"owner"`
	LeaseToken      string          `json:"lease_token,omitempty"`
	PID             int             `json:"pid,omitempty"`
	LastHeartbeatAt time.Time       `json:"last_heartbeat_at"`
	SavedAt         time.Time       `json:"saved_at"`
	WorkspaceSHA    string          `json:"workspace_sha,omitempty"`
	PendingOpID     string          `json:"pending_op_id,omitempty"`
	Notes           string          `json:"notes,omitempty"`
}

// Validate enforces identifier safety, non-negative step/PID, non-empty owner,
// and non-zero durable timestamps.
func (c Checkpoint) Validate() error {
	if err := c.ProjectID.Validate(); err != nil {
		return fmt.Errorf("%w: project_id: %w", ErrInvalidCheckpoint, err)
	}
	if err := c.TaskID.Validate(); err != nil {
		return fmt.Errorf("%w: task_id: %w", ErrInvalidCheckpoint, err)
	}
	if c.AttemptID != "" {
		if err := c.AttemptID.Validate(); err != nil {
			return fmt.Errorf("%w: attempt_id: %w", ErrInvalidCheckpoint, err)
		}
	}
	if c.PendingOpID != "" {
		if err := state.ValidateID(c.PendingOpID); err != nil {
			return fmt.Errorf("%w: pending_op_id: %w", ErrInvalidCheckpoint, err)
		}
	}
	if c.Step < 0 {
		return fmt.Errorf("%w: step must be >= 0, got %d", ErrInvalidCheckpoint, c.Step)
	}
	if c.PID < 0 {
		return fmt.Errorf("%w: pid must be >= 0, got %d", ErrInvalidCheckpoint, c.PID)
	}
	if strings.TrimSpace(c.Owner) == "" {
		return fmt.Errorf("%w: owner must not be empty", ErrInvalidCheckpoint)
	}
	if c.LastHeartbeatAt.IsZero() {
		return fmt.Errorf("%w: last_heartbeat_at must not be zero", ErrInvalidCheckpoint)
	}
	if c.SavedAt.IsZero() {
		return fmt.Errorf("%w: saved_at must not be zero", ErrInvalidCheckpoint)
	}
	return nil
}

// IsHeartbeatStale reports whether cp's LastHeartbeatAt is stale relative to now and maxAge.
// Fails closed (returns true) when timestamps are zero, maxAge <= 0, elapsed >= maxAge,
// or a backward wall-clock jump exceeds maxAge.
func IsHeartbeatStale(cp Checkpoint, now time.Time, maxAge time.Duration) bool {
	if cp.LastHeartbeatAt.IsZero() || now.IsZero() || maxAge <= 0 {
		return true
	}
	elapsed := now.UTC().Sub(cp.LastHeartbeatAt.UTC())
	if elapsed < 0 {
		return -elapsed > maxAge
	}
	return elapsed >= maxAge
}

// CheckpointOption configures a CheckpointStore.
type CheckpointOption func(*checkpointConfig)

type checkpointConfig struct {
	clock func() time.Time
}

// WithCheckpointClock injects a deterministic clock function for checkpoint heartbeats.
func WithCheckpointClock(fn func() time.Time) CheckpointOption {
	return func(c *checkpointConfig) {
		if fn != nil {
			c.clock = fn
		}
	}
}

// CheckpointStore persists per-project, per-task checkpoints under:
// <root>/projects/<projectID>/checkpoints/<taskID>.json using atomic writes (0600).
type CheckpointStore struct {
	mu      sync.Mutex
	rootDir string
	clock   func() time.Time
}

// NewCheckpointStore opens or initializes a durable CheckpointStore rooted at rootDir.
func NewCheckpointStore(rootDir string, opts ...CheckpointOption) (*CheckpointStore, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, fmt.Errorf("%w: rootDir must not be empty", ErrInvalidCheckpoint)
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("recovery: resolve rootDir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(absRoot, "projects"), 0o700); err != nil {
		return nil, fmt.Errorf("recovery: create projects dir: %w", err)
	}

	cfg := checkpointConfig{
		clock: func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	return &CheckpointStore{
		rootDir: absRoot,
		clock:   cfg.clock,
	}, nil
}

func (s *CheckpointStore) now() time.Time {
	return s.clock().UTC()
}

// SaveCheckpoint validates and atomically persists cp under its project-isolated path.
func (s *CheckpointStore) SaveCheckpoint(cp Checkpoint) (Checkpoint, error) {
	if err := cp.Validate(); err != nil {
		return Checkpoint{}, err
	}
	cp.LastHeartbeatAt = cp.LastHeartbeatAt.UTC()
	cp.SavedAt = cp.SavedAt.UTC()

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.writeCheckpointLocked(cp); err != nil {
		return Checkpoint{}, err
	}
	return cp, nil
}

// LoadCheckpoint reads and validates the persisted checkpoint for (projectID, taskID).
func (s *CheckpointStore) LoadCheckpoint(projectID state.ProjectID, taskID state.TaskID) (Checkpoint, error) {
	if err := projectID.Validate(); err != nil {
		return Checkpoint{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Checkpoint{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.readCheckpointLocked(projectID, taskID)
}

// RecordHeartbeat updates the heartbeat timestamp, saved timestamp, step, and optional notes
// on an existing durable checkpoint, validating leaseToken when the checkpoint carries one.
func (s *CheckpointStore) RecordHeartbeat(
	projectID state.ProjectID,
	taskID state.TaskID,
	leaseToken string,
	step int,
	notes string,
) (Checkpoint, error) {
	if err := projectID.Validate(); err != nil {
		return Checkpoint{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Checkpoint{}, err
	}
	if step < 0 {
		return Checkpoint{}, fmt.Errorf("%w: step must be >= 0, got %d", ErrInvalidCheckpoint, step)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cp, err := s.readCheckpointLocked(projectID, taskID)
	if err != nil {
		return Checkpoint{}, err
	}

	if cp.LeaseToken != "" {
		if subtle.ConstantTimeCompare([]byte(cp.LeaseToken), []byte(leaseToken)) != 1 {
			return Checkpoint{}, fmt.Errorf("%w: %s/%s", ErrCheckpointTokenMismatch, projectID, taskID)
		}
	}

	now := s.now()
	cp.Step = step
	cp.LastHeartbeatAt = now
	cp.SavedAt = now
	if notes != "" {
		cp.Notes = notes
	}

	if err := cp.Validate(); err != nil {
		return Checkpoint{}, err
	}
	if err := s.writeCheckpointLocked(cp); err != nil {
		return Checkpoint{}, err
	}
	return cp, nil
}

// ClearCheckpoint removes the persisted checkpoint file for (projectID, taskID) if present.
func (s *CheckpointStore) ClearCheckpoint(projectID state.ProjectID, taskID state.TaskID) error {
	if err := projectID.Validate(); err != nil {
		return err
	}
	if err := taskID.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cpPath, err := s.checkpointFilePath(projectID, taskID)
	if err != nil {
		return err
	}
	if err := os.Remove(cpPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("recovery: remove checkpoint: %w", err)
	}
	syncDirBestEffort(filepath.Dir(cpPath))
	return nil
}

func (s *CheckpointStore) readCheckpointLocked(projectID state.ProjectID, taskID state.TaskID) (Checkpoint, error) {
	cpPath, err := s.checkpointFilePath(projectID, taskID)
	if err != nil {
		return Checkpoint{}, err
	}
	raw, err := os.ReadFile(cpPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Checkpoint{}, fmt.Errorf("%w: %s/%s", ErrCheckpointNotFound, projectID, taskID)
		}
		return Checkpoint{}, fmt.Errorf("recovery: read checkpoint: %w", err)
	}

	var cp Checkpoint
	if err := json.Unmarshal(raw, &cp); err != nil {
		return Checkpoint{}, fmt.Errorf("recovery: decode checkpoint %s/%s: %w", projectID, taskID, err)
	}
	if cp.ProjectID != projectID || cp.TaskID != taskID {
		return Checkpoint{}, fmt.Errorf("%w: expected %s/%s, got %s/%s",
			ErrCheckpointIntegrity, projectID, taskID, cp.ProjectID, cp.TaskID)
	}
	if err := cp.Validate(); err != nil {
		return Checkpoint{}, err
	}
	return cp, nil
}

func (s *CheckpointStore) writeCheckpointLocked(cp Checkpoint) error {
	cpPath, err := s.checkpointFilePath(cp.ProjectID, cp.TaskID)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return fmt.Errorf("recovery: marshal checkpoint: %w", err)
	}
	raw = append(raw, '\n')
	if err := writeFileAtomic(cpPath, raw, 0o600); err != nil {
		return fmt.Errorf("recovery: persist checkpoint %s/%s: %w", cp.ProjectID, cp.TaskID, err)
	}
	return nil
}

func (s *CheckpointStore) checkpointFilePath(projectID state.ProjectID, taskID state.TaskID) (string, error) {
	return projectSubpath(s.rootDir, projectID, "checkpoints", string(taskID)+".json")
}

func projectSubpath(rootDir string, projectID state.ProjectID, elems ...string) (string, error) {
	if err := projectID.Validate(); err != nil {
		return "", err
	}
	base := filepath.Join(rootDir, "projects", string(projectID))
	parts := append([]string{base}, elems...)
	target := filepath.Clean(filepath.Join(parts...))

	rel, err := filepath.Rel(base, target)
	if err != nil {
		return "", fmt.Errorf("recovery: resolve project path: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: path escapes project directory", state.ErrInvalidID)
	}
	return target, nil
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
	syncDirBestEffort(dir)
	return nil
}

func syncDirBestEffort(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
