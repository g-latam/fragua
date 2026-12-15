package state

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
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

// Sentinel errors returned by durable lease operations.
var (
	ErrLeaseConflict = errors.New("state: lease conflict")
	ErrLeaseExpired  = errors.New("state: lease expired")
	ErrLeaseNotFound = errors.New("state: lease not found")
	ErrInvalidLease  = errors.New("state: invalid lease request")
)

// Lease represents an exclusive, time-bounded execution claim over a task inside a project.
type Lease struct {
	ProjectID   ProjectID `json:"project_id"`
	TaskID      TaskID    `json:"task_id"`
	Owner       string    `json:"owner"`
	Token       string    `json:"token"`
	AcquiredAt  time.Time `json:"acquired_at"`
	HeartbeatAt time.Time `json:"heartbeat_at"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// IsActiveAt reports whether the lease is still active at instant now.
// At now == ExpiresAt or later, the lease is expired.
func (l Lease) IsActiveAt(now time.Time) bool {
	return now.Before(l.ExpiresAt)
}

// LeaseOption configures a LeaseManager.
type LeaseOption func(*leaseConfig)

type leaseConfig struct {
	clock                 func() time.Time
	projectConcurrencyOne bool
}

// WithLeaseClock injects a deterministic clock function for lease acquisition, heartbeats, and expiry.
func WithLeaseClock(fn func() time.Time) LeaseOption {
	return func(c *leaseConfig) {
		if fn != nil {
			c.clock = fn
		}
	}
}

// WithLeaseProjectConcurrencyOne enforces at most one active lease across all tasks in a given project.
func WithLeaseProjectConcurrencyOne(enabled bool) LeaseOption {
	return func(c *leaseConfig) {
		c.projectConcurrencyOne = enabled
	}
}

// LeaseManager provides durable, file-backed mutual exclusion leases isolated per project.
type LeaseManager struct {
	mu                    sync.Mutex
	rootDir               string
	clock                 func() time.Time
	projectConcurrencyOne bool
}

// NewLeaseManager constructs a durable LeaseManager rooted at rootDir.
func NewLeaseManager(rootDir string, opts ...LeaseOption) (*LeaseManager, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, fmt.Errorf("%w: rootDir must not be empty", ErrInvalidLease)
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("state: resolve rootDir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(absRoot, "projects"), 0o700); err != nil {
		return nil, fmt.Errorf("state: create projects dir: %w", err)
	}

	cfg := leaseConfig{
		clock: func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	return &LeaseManager{
		rootDir:               absRoot,
		clock:                 cfg.clock,
		projectConcurrencyOne: cfg.projectConcurrencyOne,
	}, nil
}

func (m *LeaseManager) now() time.Time {
	return m.clock().UTC()
}

// AcquireLease claims exclusive ownership of (projectID, taskID) for ttl.
// If projectConcurrencyOne is enabled, it also enforces that no other task in projectID has an active lease.
func (m *LeaseManager) AcquireLease(projectID ProjectID, taskID TaskID, owner string, ttl time.Duration) (Lease, error) {
	if err := projectID.Validate(); err != nil {
		return Lease{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Lease{}, err
	}
	if strings.TrimSpace(owner) == "" {
		return Lease{}, fmt.Errorf("%w: owner must not be empty", ErrInvalidLease)
	}
	if ttl <= 0 {
		return Lease{}, fmt.Errorf("%w: ttl must be > 0", ErrInvalidLease)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()

	leasePath, err := m.leaseFilePath(projectID, taskID)
	if err != nil {
		return Lease{}, err
	}

	existing, err := readLeaseFile(leasePath)
	if err == nil {
		if existing.IsActiveAt(now) {
			return Lease{}, fmt.Errorf("%w: task %s/%s already leased by %q until %s",
				ErrLeaseConflict, projectID, taskID, existing.Owner, existing.ExpiresAt.Format(time.RFC3339Nano))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Lease{}, err
	}

	if m.projectConcurrencyOne {
		leases, err := m.listProjectLeasesLocked(projectID)
		if err != nil {
			return Lease{}, err
		}
		for _, other := range leases {
			if other.TaskID == taskID {
				continue
			}
			if other.IsActiveAt(now) {
				return Lease{}, fmt.Errorf("%w: project %s concurrency=1 slot held by task %s (owner %q)",
					ErrLeaseConflict, projectID, other.TaskID, other.Owner)
			}
		}
	}

	token, err := generateLeaseToken()
	if err != nil {
		return Lease{}, err
	}

	lease := Lease{
		ProjectID:   projectID,
		TaskID:      taskID,
		Owner:       owner,
		Token:       token,
		AcquiredAt:  now,
		HeartbeatAt: now,
		ExpiresAt:   now.Add(ttl),
	}

	raw, err := json.MarshalIndent(lease, "", "  ")
	if err != nil {
		return Lease{}, fmt.Errorf("state: marshal lease: %w", err)
	}
	raw = append(raw, '\n')

	if err := writeFileAtomic(leasePath, raw, 0o600); err != nil {
		return Lease{}, fmt.Errorf("state: persist lease: %w", err)
	}

	return lease, nil
}

// RenewLease extends the lease deadline for an active lease matching token.
func (m *LeaseManager) RenewLease(projectID ProjectID, taskID TaskID, token string, ttl time.Duration) (Lease, error) {
	if err := projectID.Validate(); err != nil {
		return Lease{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Lease{}, err
	}
	if strings.TrimSpace(token) == "" {
		return Lease{}, fmt.Errorf("%w: token must not be empty", ErrInvalidLease)
	}
	if ttl <= 0 {
		return Lease{}, fmt.Errorf("%w: ttl must be > 0", ErrInvalidLease)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	leasePath, err := m.leaseFilePath(projectID, taskID)
	if err != nil {
		return Lease{}, err
	}

	lease, err := readLeaseFile(leasePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Lease{}, fmt.Errorf("%w: %s/%s", ErrLeaseNotFound, projectID, taskID)
		}
		return Lease{}, err
	}

	if subtle.ConstantTimeCompare([]byte(lease.Token), []byte(token)) != 1 {
		return Lease{}, fmt.Errorf("%w: lease token mismatch for %s/%s", ErrLeaseConflict, projectID, taskID)
	}

	now := m.now()
	if !lease.IsActiveAt(now) {
		return Lease{}, fmt.Errorf("%w: lease for %s/%s expired at %s",
			ErrLeaseExpired, projectID, taskID, lease.ExpiresAt.Format(time.RFC3339Nano))
	}

	lease.HeartbeatAt = now
	lease.ExpiresAt = now.Add(ttl)

	raw, err := json.MarshalIndent(lease, "", "  ")
	if err != nil {
		return Lease{}, fmt.Errorf("state: marshal renewed lease: %w", err)
	}
	raw = append(raw, '\n')

	if err := writeFileAtomic(leasePath, raw, 0o600); err != nil {
		return Lease{}, fmt.Errorf("state: persist renewed lease: %w", err)
	}

	return lease, nil
}

// ReleaseLease releases an active lease matching token and removes its durable record.
func (m *LeaseManager) ReleaseLease(projectID ProjectID, taskID TaskID, token string) error {
	if err := projectID.Validate(); err != nil {
		return err
	}
	if err := taskID.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("%w: token must not be empty", ErrInvalidLease)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	leasePath, err := m.leaseFilePath(projectID, taskID)
	if err != nil {
		return err
	}

	lease, err := readLeaseFile(leasePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s/%s", ErrLeaseNotFound, projectID, taskID)
		}
		return err
	}

	if subtle.ConstantTimeCompare([]byte(lease.Token), []byte(token)) != 1 {
		return fmt.Errorf("%w: lease token mismatch for %s/%s", ErrLeaseConflict, projectID, taskID)
	}

	now := m.now()
	if !lease.IsActiveAt(now) {
		return fmt.Errorf("%w: lease for %s/%s expired at %s",
			ErrLeaseExpired, projectID, taskID, lease.ExpiresAt.Format(time.RFC3339Nano))
	}

	if err := os.Remove(leasePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s/%s", ErrLeaseNotFound, projectID, taskID)
		}
		return fmt.Errorf("state: remove lease file: %w", err)
	}
	syncDirBestEffort(filepath.Dir(leasePath))
	return nil
}

// InspectLease returns the durable lease record for (projectID, taskID), whether active or expired.
func (m *LeaseManager) InspectLease(projectID ProjectID, taskID TaskID) (Lease, error) {
	if err := projectID.Validate(); err != nil {
		return Lease{}, err
	}
	if err := taskID.Validate(); err != nil {
		return Lease{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	leasePath, err := m.leaseFilePath(projectID, taskID)
	if err != nil {
		return Lease{}, err
	}

	lease, err := readLeaseFile(leasePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Lease{}, fmt.Errorf("%w: %s/%s", ErrLeaseNotFound, projectID, taskID)
		}
		return Lease{}, err
	}
	return lease, nil
}

// IsLeaseActive reports whether (projectID, taskID) currently holds an unexpired lease.
func (m *LeaseManager) IsLeaseActive(projectID ProjectID, taskID TaskID) (bool, error) {
	if err := projectID.Validate(); err != nil {
		return false, err
	}
	if err := taskID.Validate(); err != nil {
		return false, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	leasePath, err := m.leaseFilePath(projectID, taskID)
	if err != nil {
		return false, err
	}

	lease, err := readLeaseFile(leasePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return lease.IsActiveAt(m.now()), nil
}

// ListProjectLeases returns all persisted leases (active or expired) inside projectID.
func (m *LeaseManager) ListProjectLeases(projectID ProjectID) ([]Lease, error) {
	if err := projectID.Validate(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	return m.listProjectLeasesLocked(projectID)
}

func (m *LeaseManager) listProjectLeasesLocked(projectID ProjectID) ([]Lease, error) {
	leasesDir, err := projectSubpath(m.rootDir, projectID, "leases")
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(leasesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Lease{}, nil
		}
		return nil, fmt.Errorf("state: read leases dir: %w", err)
	}

	out := make([]Lease, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		p := filepath.Join(leasesDir, entry.Name())
		l, err := readLeaseFile(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if l.ProjectID != projectID {
			return nil, fmt.Errorf("state: cross-project lease integrity violation in %s", p)
		}
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].TaskID < out[j].TaskID
	})
	return out, nil
}

func (m *LeaseManager) leaseFilePath(projectID ProjectID, taskID TaskID) (string, error) {
	return projectSubpath(m.rootDir, projectID, "leases", string(taskID)+".json")
}

func readLeaseFile(path string) (Lease, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Lease{}, err
	}
	var lease Lease
	if err := json.Unmarshal(raw, &lease); err != nil {
		return Lease{}, fmt.Errorf("state: decode lease %s: %w", filepath.Base(path), err)
	}
	return lease, nil
}

func generateLeaseToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("state: generate lease token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// projectSubpath resolves <rootDir>/projects/<projectID>/<elems...> and enforces strict containment.
func projectSubpath(rootDir string, projectID ProjectID, elems ...string) (string, error) {
	if err := projectID.Validate(); err != nil {
		return "", err
	}
	base := filepath.Join(rootDir, "projects", string(projectID))
	parts := append([]string{base}, elems...)
	target := filepath.Clean(filepath.Join(parts...))

	rel, err := filepath.Rel(base, target)
	if err != nil {
		return "", fmt.Errorf("state: resolve project path: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: path escapes project directory", ErrInvalidID)
	}
	return target, nil
}

// writeFileAtomic writes data to a sibling temp file, fsyncs it, and atomically renames it into place.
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
