package recovery

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/state"
)

func TestCheckpointStoreSaveLoadAndPersistenceAcrossReopen(t *testing.T) {
	root := t.TempDir()
	baseTime := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	store, err := NewCheckpointStore(root, WithCheckpointClock(func() time.Time { return baseTime }))
	if err != nil {
		t.Fatalf("NewCheckpointStore() unexpected error: %v", err)
	}

	cp := Checkpoint{
		ProjectID:       state.ProjectID("proj-alpha"),
		TaskID:          state.TaskID("task-1"),
		AttemptID:       state.AttemptID("att-1"),
		Step:            3,
		Owner:           "worker-local-1",
		LeaseToken:      "tok-abc123",
		PID:             4242,
		LastHeartbeatAt: baseTime,
		SavedAt:         baseTime,
		WorkspaceSHA:    "deadbeef0123456789",
		PendingOpID:     "op-write-1",
		Notes:           "running go test inside sandbox",
	}

	saved, err := store.SaveCheckpoint(cp)
	if err != nil {
		t.Fatalf("SaveCheckpoint() unexpected error: %v", err)
	}
	if saved.Step != 3 || saved.PID != 4242 || saved.PendingOpID != "op-write-1" {
		t.Fatalf("unexpected saved checkpoint: %+v", saved)
	}

	expectedPath := filepath.Join(root, "projects", "proj-alpha", "checkpoints", "task-1.json")
	info, err := os.Stat(expectedPath)
	if err != nil {
		t.Fatalf("expected checkpoint file at %s: %v", expectedPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected checkpoint file mode 0600, got %04o", perm)
	}

	// Simulate host restart / fresh process opening durable store from disk.
	reopened, err := NewCheckpointStore(root, WithCheckpointClock(func() time.Time { return baseTime.Add(5 * time.Minute) }))
	if err != nil {
		t.Fatalf("reopen NewCheckpointStore() error: %v", err)
	}
	loaded, err := reopened.LoadCheckpoint("proj-alpha", "task-1")
	if err != nil {
		t.Fatalf("LoadCheckpoint() after reopen error: %v", err)
	}
	if loaded.ProjectID != cp.ProjectID ||
		loaded.TaskID != cp.TaskID ||
		loaded.AttemptID != cp.AttemptID ||
		loaded.Step != cp.Step ||
		loaded.Owner != cp.Owner ||
		loaded.LeaseToken != cp.LeaseToken ||
		loaded.PID != cp.PID ||
		!loaded.LastHeartbeatAt.Equal(cp.LastHeartbeatAt) ||
		!loaded.SavedAt.Equal(cp.SavedAt) ||
		loaded.WorkspaceSHA != cp.WorkspaceSHA ||
		loaded.PendingOpID != cp.PendingOpID ||
		loaded.Notes != cp.Notes {
		t.Fatalf("loaded checkpoint mismatch:\ngot:  %+v\nwant: %+v", loaded, cp)
	}
}

func TestCheckpointStoreProjectIsolationAndIntegrity(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)

	store, err := NewCheckpointStore(root, WithCheckpointClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewCheckpointStore() error: %v", err)
	}

	cpA := Checkpoint{
		ProjectID:       "proj-a",
		TaskID:          "shared-task",
		Step:            1,
		Owner:           "worker-a",
		LeaseToken:      "tok-a",
		LastHeartbeatAt: now,
		SavedAt:         now,
	}
	cpB := Checkpoint{
		ProjectID:       "proj-b",
		TaskID:          "shared-task",
		Step:            7,
		Owner:           "worker-b",
		LeaseToken:      "tok-b",
		LastHeartbeatAt: now,
		SavedAt:         now,
	}

	if _, err := store.SaveCheckpoint(cpA); err != nil {
		t.Fatalf("save proj-a error: %v", err)
	}
	if _, err := store.SaveCheckpoint(cpB); err != nil {
		t.Fatalf("save proj-b error: %v", err)
	}

	if err := store.ClearCheckpoint("proj-a", "shared-task"); err != nil {
		t.Fatalf("ClearCheckpoint(proj-a) error: %v", err)
	}

	if _, err := store.LoadCheckpoint("proj-a", "shared-task"); !errors.Is(err, ErrCheckpointNotFound) {
		t.Fatalf("expected ErrCheckpointNotFound for cleared proj-a, got %v", err)
	}

	gotB, err := store.LoadCheckpoint("proj-b", "shared-task")
	if err != nil {
		t.Fatalf("LoadCheckpoint(proj-b) should remain unaffected: %v", err)
	}
	if gotB.Step != 7 || gotB.Owner != "worker-b" {
		t.Fatalf("unexpected proj-b checkpoint: %+v", gotB)
	}

	// Tamper with proj-b file to simulate cross-project corruption.
	tamperPath := filepath.Join(root, "projects", "proj-b", "checkpoints", "shared-task.json")
	tampered := `{"project_id":"proj-a","task_id":"shared-task","step":7,"owner":"worker-b","last_heartbeat_at":"2026-12-15T11:00:00Z","saved_at":"2026-12-15T11:00:00Z"}`
	if err := os.WriteFile(tamperPath, []byte(tampered), 0o600); err != nil {
		t.Fatalf("write tampered checkpoint: %v", err)
	}
	if _, err := store.LoadCheckpoint("proj-b", "shared-task"); !errors.Is(err, ErrCheckpointIntegrity) {
		t.Fatalf("expected ErrCheckpointIntegrity on cross-project tampering, got %v", err)
	}
}

func TestCheckpointValidationRejectsInvalidInputs(t *testing.T) {
	if _, err := NewCheckpointStore("   "); !errors.Is(err, ErrInvalidCheckpoint) {
		t.Fatalf("expected ErrInvalidCheckpoint for empty rootDir, got %v", err)
	}

	root := t.TempDir()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	store, err := NewCheckpointStore(root, WithCheckpointClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewCheckpointStore() error: %v", err)
	}

	valid := func() Checkpoint {
		return Checkpoint{
			ProjectID:       "proj-1",
			TaskID:          "task-1",
			AttemptID:       "att-1",
			Step:            0,
			Owner:           "worker-1",
			LeaseToken:      "tok-1",
			PID:             100,
			LastHeartbeatAt: now,
			SavedAt:         now,
		}
	}

	cases := []struct {
		name   string
		mutate func(*Checkpoint)
	}{
		{name: "traversal project id", mutate: func(c *Checkpoint) { c.ProjectID = "../escape" }},
		{name: "slash project id", mutate: func(c *Checkpoint) { c.ProjectID = "proj/sub" }},
		{name: "traversal task id", mutate: func(c *Checkpoint) { c.TaskID = "..\\escape" }},
		{name: "empty task id", mutate: func(c *Checkpoint) { c.TaskID = "" }},
		{name: "traversal attempt id", mutate: func(c *Checkpoint) { c.AttemptID = "../att" }},
		{name: "traversal pending op id", mutate: func(c *Checkpoint) { c.PendingOpID = "../op" }},
		{name: "negative step", mutate: func(c *Checkpoint) { c.Step = -1 }},
		{name: "negative pid", mutate: func(c *Checkpoint) { c.PID = -5 }},
		{name: "empty owner", mutate: func(c *Checkpoint) { c.Owner = "   " }},
		{name: "zero last heartbeat", mutate: func(c *Checkpoint) { c.LastHeartbeatAt = time.Time{} }},
		{name: "zero saved at", mutate: func(c *Checkpoint) { c.SavedAt = time.Time{} }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := valid()
			tc.mutate(&cp)
			if _, err := store.SaveCheckpoint(cp); err == nil {
				t.Fatalf("SaveCheckpoint(%s) expected error, got nil", tc.name)
			}
		})
	}

	if _, err := store.LoadCheckpoint("../evil", "task-1"); !errors.Is(err, state.ErrInvalidID) {
		t.Fatalf("LoadCheckpoint traversal projectID expected state.ErrInvalidID, got %v", err)
	}
	if err := store.ClearCheckpoint("proj-1", "../evil"); !errors.Is(err, state.ErrInvalidID) {
		t.Fatalf("ClearCheckpoint traversal taskID expected state.ErrInvalidID, got %v", err)
	}
}

func TestCheckpointStoreRecordHeartbeatAndClear(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	store, err := NewCheckpointStore(root, WithCheckpointClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewCheckpointStore() error: %v", err)
	}

	// Missing checkpoint fails.
	if _, err := store.RecordHeartbeat("proj-1", "task-1", "tok-1", 1, "beat"); !errors.Is(err, ErrCheckpointNotFound) {
		t.Fatalf("RecordHeartbeat missing expected ErrCheckpointNotFound, got %v", err)
	}

	_, err = store.SaveCheckpoint(Checkpoint{
		ProjectID:       "proj-1",
		TaskID:          "task-1",
		AttemptID:       "att-1",
		Step:            1,
		Owner:           "worker-1",
		LeaseToken:      "tok-secret",
		PID:             2222,
		LastHeartbeatAt: now,
		SavedAt:         now,
		Notes:           "initial",
	})
	if err != nil {
		t.Fatalf("SaveCheckpoint() error: %v", err)
	}

	// Wrong lease token must be rejected.
	if _, err := store.RecordHeartbeat("proj-1", "task-1", "wrong-tok", 2, "hijack"); !errors.Is(err, ErrCheckpointTokenMismatch) {
		t.Fatalf("RecordHeartbeat wrong token expected ErrCheckpointTokenMismatch, got %v", err)
	}

	// Negative step must be rejected.
	if _, err := store.RecordHeartbeat("proj-1", "task-1", "tok-secret", -1, "bad"); !errors.Is(err, ErrInvalidCheckpoint) {
		t.Fatalf("RecordHeartbeat negative step expected ErrInvalidCheckpoint, got %v", err)
	}

	// Advance clock and record valid heartbeat.
	now = now.Add(12 * time.Second)
	updated, err := store.RecordHeartbeat("proj-1", "task-1", "tok-secret", 2, "step 2 running")
	if err != nil {
		t.Fatalf("RecordHeartbeat() valid error: %v", err)
	}
	if !updated.LastHeartbeatAt.Equal(now) || !updated.SavedAt.Equal(now) {
		t.Fatalf("expected heartbeat & saved timestamps %s, got %s / %s", now, updated.LastHeartbeatAt, updated.SavedAt)
	}
	if updated.Step != 2 || updated.Notes != "step 2 running" {
		t.Fatalf("unexpected updated checkpoint: %+v", updated)
	}

	// ClearCheckpoint is idempotent.
	if err := store.ClearCheckpoint("proj-1", "task-1"); err != nil {
		t.Fatalf("ClearCheckpoint() first error: %v", err)
	}
	if err := store.ClearCheckpoint("proj-1", "task-1"); err != nil {
		t.Fatalf("ClearCheckpoint() idempotent second call error: %v", err)
	}
}

func TestIsHeartbeatStale(t *testing.T) {
	base := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
	cp := Checkpoint{LastHeartbeatAt: base}

	if IsHeartbeatStale(cp, base, 30*time.Second) {
		t.Fatalf("expected heartbeat at exact beat instant to be fresh")
	}
	if IsHeartbeatStale(cp, base.Add(29*time.Second), 30*time.Second) {
		t.Fatalf("expected heartbeat before maxAge to be fresh")
	}
	if !IsHeartbeatStale(cp, base.Add(30*time.Second), 30*time.Second) {
		t.Fatalf("expected heartbeat at exact maxAge boundary to be stale")
	}
	if !IsHeartbeatStale(cp, base.Add(2*time.Hour), 30*time.Second) {
		t.Fatalf("expected heartbeat after host suspension jump to be stale")
	}
	if !IsHeartbeatStale(Checkpoint{}, base, 30*time.Second) {
		t.Fatalf("expected zero LastHeartbeatAt to be stale")
	}
	if !IsHeartbeatStale(cp, time.Time{}, 30*time.Second) {
		t.Fatalf("expected zero now to be stale")
	}
	if !IsHeartbeatStale(cp, base, 0) || !IsHeartbeatStale(cp, base, -5*time.Second) {
		t.Fatalf("expected non-positive maxAge to fail closed as stale")
	}
	if !IsHeartbeatStale(cp, base.Add(-2*time.Minute), 30*time.Second) {
		t.Fatalf("expected large backward wall-clock jump to be treated as stale")
	}
}

func TestCheckpointStoreConcurrentAccess(t *testing.T) {
	root := t.TempDir()
	base := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)

	var clockMu sync.Mutex
	cur := base
	store, err := NewCheckpointStore(root, WithCheckpointClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		cur = cur.Add(time.Millisecond)
		return cur
	}))
	if err != nil {
		t.Fatalf("NewCheckpointStore() error: %v", err)
	}

	_, err = store.SaveCheckpoint(Checkpoint{
		ProjectID:       "proj-race",
		TaskID:          "task-race",
		Step:            0,
		Owner:           "worker-1",
		LeaseToken:      "tok-race",
		LastHeartbeatAt: base,
		SavedAt:         base,
	})
	if err != nil {
		t.Fatalf("seed SaveCheckpoint() error: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 16; i++ {
		step := i + 1
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := store.RecordHeartbeat("proj-race", "task-race", "tok-race", step, "concurrent"); err != nil {
				errs <- err
				return
			}
			if _, err := store.LoadCheckpoint("proj-race", "task-race"); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent checkpoint operation failed: %v", err)
	}
}
