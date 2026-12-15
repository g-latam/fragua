package state

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestLeaseManager_LifecycleAndDurability(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC))

	mgr, err := NewLeaseManager(dir, WithLeaseClock(clk.Now))
	if err != nil {
		t.Fatalf("NewLeaseManager failed: %v", err)
	}

	active, err := mgr.IsLeaseActive("proj-a", "task-1")
	if err != nil || active {
		t.Fatalf("IsLeaseActive before acquire = (%v, %v), want (false, nil)", active, err)
	}
	if _, err := mgr.InspectLease("proj-a", "task-1"); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("InspectLease before acquire err = %v, want ErrLeaseNotFound", err)
	}

	lease, err := mgr.AcquireLease("proj-a", "task-1", "worker-1", 30*time.Second)
	if err != nil {
		t.Fatalf("AcquireLease failed: %v", err)
	}
	if lease.ProjectID != "proj-a" || lease.TaskID != "task-1" || lease.Owner != "worker-1" {
		t.Fatalf("unexpected lease metadata: %+v", lease)
	}
	if lease.Token == "" {
		t.Fatal("expected non-empty lease token")
	}
	if !lease.ExpiresAt.Equal(clk.Now().Add(30 * time.Second)) {
		t.Fatalf("ExpiresAt = %v, want %v", lease.ExpiresAt, clk.Now().Add(30*time.Second))
	}

	// Second acquire while active must fail with ErrLeaseConflict.
	if _, err := mgr.AcquireLease("proj-a", "task-1", "worker-2", 30*time.Second); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("concurrent acquire err = %v, want ErrLeaseConflict", err)
	}

	// Re-open a brand-new LeaseManager on the same rootDir and verify durability.
	mgr2, err := NewLeaseManager(dir, WithLeaseClock(clk.Now))
	if err != nil {
		t.Fatalf("NewLeaseManager reopen failed: %v", err)
	}
	inspected, err := mgr2.InspectLease("proj-a", "task-1")
	if err != nil {
		t.Fatalf("InspectLease after reopen failed: %v", err)
	}
	if inspected != lease {
		t.Fatalf("inspected lease mismatch after reopen:\ngot:  %+v\nwant: %+v", inspected, lease)
	}
	active, err = mgr2.IsLeaseActive("proj-a", "task-1")
	if err != nil || !active {
		t.Fatalf("IsLeaseActive after reopen = (%v, %v), want (true, nil)", active, err)
	}

	// Advance clock by 15s and renew with valid token.
	clk.Advance(15 * time.Second)
	renewed, err := mgr2.RenewLease("proj-a", "task-1", lease.Token, 45*time.Second)
	if err != nil {
		t.Fatalf("RenewLease failed: %v", err)
	}
	if !renewed.HeartbeatAt.Equal(clk.Now()) || !renewed.ExpiresAt.Equal(clk.Now().Add(45*time.Second)) {
		t.Fatalf("unexpected renewed timestamps: %+v", renewed)
	}
	if !renewed.AcquiredAt.Equal(lease.AcquiredAt) || renewed.Token != lease.Token {
		t.Fatalf("renew must preserve AcquiredAt and Token: got %+v, want %+v", renewed, lease)
	}

	// Release with valid token.
	if err := mgr2.ReleaseLease("proj-a", "task-1", lease.Token); err != nil {
		t.Fatalf("ReleaseLease failed: %v", err)
	}
	active, err = mgr2.IsLeaseActive("proj-a", "task-1")
	if err != nil || active {
		t.Fatalf("IsLeaseActive after release = (%v, %v), want (false, nil)", active, err)
	}
	if err := mgr2.ReleaseLease("proj-a", "task-1", lease.Token); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("second ReleaseLease err = %v, want ErrLeaseNotFound", err)
	}
}

func TestLeaseManager_ExpiryStaleTakeoverAndWrongToken(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 15, 4, 0, 0, 0, time.UTC))

	mgr, err := NewLeaseManager(dir, WithLeaseClock(clk.Now))
	if err != nil {
		t.Fatalf("NewLeaseManager failed: %v", err)
	}

	first, err := mgr.AcquireLease("proj-a", "task-1", "worker-1", 10*time.Second)
	if err != nil {
		t.Fatalf("AcquireLease failed: %v", err)
	}

	// Wrong token rejected while active.
	if _, err := mgr.RenewLease("proj-a", "task-1", "wrong-token", 10*time.Second); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("RenewLease wrong token err = %v, want ErrLeaseConflict", err)
	}
	if err := mgr.ReleaseLease("proj-a", "task-1", "wrong-token"); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("ReleaseLease wrong token err = %v, want ErrLeaseConflict", err)
	}

	// Advance to exact expiration boundary: lease is no longer active.
	clk.Advance(10 * time.Second)
	active, err := mgr.IsLeaseActive("proj-a", "task-1")
	if err != nil || active {
		t.Fatalf("IsLeaseActive at expiry boundary = (%v, %v), want (false, nil)", active, err)
	}

	// Original owner cannot renew or release expired lease.
	if _, err := mgr.RenewLease("proj-a", "task-1", first.Token, 10*time.Second); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("RenewLease after expiry err = %v, want ErrLeaseExpired", err)
	}
	if err := mgr.ReleaseLease("proj-a", "task-1", first.Token); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("ReleaseLease after expiry err = %v, want ErrLeaseExpired", err)
	}

	// Worker-2 takes over stale lease cleanly with a new token.
	second, err := mgr.AcquireLease("proj-a", "task-1", "worker-2", 20*time.Second)
	if err != nil {
		t.Fatalf("stale lease takeover failed: %v", err)
	}
	if second.Owner != "worker-2" {
		t.Fatalf("takeover owner = %q, want worker-2", second.Owner)
	}
	if second.Token == first.Token {
		t.Fatal("takeover must issue a distinct token")
	}

	// Stale worker-1 token is rejected against worker-2's active lease.
	if _, err := mgr.RenewLease("proj-a", "task-1", first.Token, 20*time.Second); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("stale token RenewLease err = %v, want ErrLeaseConflict", err)
	}
	if err := mgr.ReleaseLease("proj-a", "task-1", first.Token); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("stale token ReleaseLease err = %v, want ErrLeaseConflict", err)
	}
}

func TestLeaseManager_ProjectConcurrencyOneSlot(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC))

	mgr, err := NewLeaseManager(dir, WithLeaseClock(clk.Now), WithLeaseProjectConcurrencyOne(true))
	if err != nil {
		t.Fatalf("NewLeaseManager failed: %v", err)
	}

	l1, err := mgr.AcquireLease("proj-a", "task-1", "worker-1", 30*time.Second)
	if err != nil {
		t.Fatalf("AcquireLease proj-a/task-1 failed: %v", err)
	}

	// Another task in the SAME project must be blocked by concurrency=1 slot.
	if _, err := mgr.AcquireLease("proj-a", "task-2", "worker-2", 30*time.Second); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("AcquireLease proj-a/task-2 while task-1 active err = %v, want ErrLeaseConflict", err)
	}

	// A DIFFERENT project is isolated and acquires its own slot cleanly.
	lB, err := mgr.AcquireLease("proj-b", "task-1", "worker-b", 30*time.Second)
	if err != nil {
		t.Fatalf("AcquireLease proj-b/task-1 failed: %v", err)
	}
	if lB.ProjectID != "proj-b" {
		t.Fatalf("unexpected proj-b lease: %+v", lB)
	}

	// Once proj-a/task-1 expires, proj-a/task-2 can acquire the project slot.
	clk.Advance(31 * time.Second)
	l2, err := mgr.AcquireLease("proj-a", "task-2", "worker-2", 30*time.Second)
	if err != nil {
		t.Fatalf("AcquireLease proj-a/task-2 after task-1 expiry failed: %v", err)
	}
	if l2.TaskID != "task-2" || l2.Owner != "worker-2" {
		t.Fatalf("unexpected proj-a/task-2 lease: %+v", l2)
	}

	// Release l2 and confirm l1 is still expired.
	if err := mgr.ReleaseLease("proj-a", "task-2", l2.Token); err != nil {
		t.Fatalf("ReleaseLease proj-a/task-2 failed: %v", err)
	}
	if err := mgr.ReleaseLease("proj-a", "task-1", l1.Token); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("ReleaseLease expired proj-a/task-1 err = %v, want ErrLeaseExpired", err)
	}
}

func TestLeaseManager_ConcurrentRaceMutualExclusion(t *testing.T) {
	t.Run("same task mutual exclusion", func(t *testing.T) {
		dir := t.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC))
		mgr, err := NewLeaseManager(dir, WithLeaseClock(clk.Now))
		if err != nil {
			t.Fatalf("NewLeaseManager failed: %v", err)
		}

		const workers = 20
		var won atomic.Int32
		var conflicts atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})

		for i := 0; i < workers; i++ {
			wg.Add(1)
			owner := fmt.Sprintf("worker-%d", i)
			go func() {
				defer wg.Done()
				<-start
				_, err := mgr.AcquireLease("proj-race", "task-1", owner, time.Minute)
				if err == nil {
					won.Add(1)
					return
				}
				if errors.Is(err, ErrLeaseConflict) {
					conflicts.Add(1)
					return
				}
				t.Errorf("unexpected error from AcquireLease: %v", err)
			}()
		}

		close(start)
		wg.Wait()

		if won.Load() != 1 || conflicts.Load() != workers-1 {
			t.Fatalf("won=%d conflicts=%d, want won=1 conflicts=%d", won.Load(), conflicts.Load(), workers-1)
		}
	})

	t.Run("project concurrency=1 mutual exclusion", func(t *testing.T) {
		dir := t.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC))
		mgr, err := NewLeaseManager(dir, WithLeaseClock(clk.Now), WithLeaseProjectConcurrencyOne(true))
		if err != nil {
			t.Fatalf("NewLeaseManager failed: %v", err)
		}

		const workers = 16
		var won atomic.Int32
		var conflicts atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})

		for i := 0; i < workers; i++ {
			wg.Add(1)
			taskID := TaskID(fmt.Sprintf("task-%d", i))
			owner := fmt.Sprintf("worker-%d", i)
			go func() {
				defer wg.Done()
				<-start
				_, err := mgr.AcquireLease("proj-slot", taskID, owner, time.Minute)
				if err == nil {
					won.Add(1)
					return
				}
				if errors.Is(err, ErrLeaseConflict) {
					conflicts.Add(1)
					return
				}
				t.Errorf("unexpected error from AcquireLease: %v", err)
			}()
		}

		close(start)
		wg.Wait()

		if won.Load() != 1 || conflicts.Load() != workers-1 {
			t.Fatalf("won=%d conflicts=%d, want won=1 conflicts=%d", won.Load(), conflicts.Load(), workers-1)
		}
	})
}

func TestLeaseManager_InputValidation(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewLeaseManager(dir)
	if err != nil {
		t.Fatalf("NewLeaseManager failed: %v", err)
	}

	if _, err := mgr.AcquireLease("../escape", "task-1", "worker", time.Second); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("expected ErrInvalidID for bad project, got %v", err)
	}
	if _, err := mgr.AcquireLease("proj-a", "bad/task", "worker", time.Second); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("expected ErrInvalidID for bad task, got %v", err)
	}
	if _, err := mgr.AcquireLease("proj-a", "task-1", "   ", time.Second); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("expected ErrInvalidLease for empty owner, got %v", err)
	}
	if _, err := mgr.AcquireLease("proj-a", "task-1", "worker", 0); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("expected ErrInvalidLease for non-positive TTL, got %v", err)
	}
	if _, err := mgr.RenewLease("proj-a", "task-1", "", time.Second); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("expected ErrInvalidLease for empty token on renew, got %v", err)
	}
	if err := mgr.ReleaseLease("proj-a", "task-1", ""); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("expected ErrInvalidLease for empty token on release, got %v", err)
	}
}
