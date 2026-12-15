package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/g-latam/fragua/internal/state"
)

func TestServer_ConcurrentPublishApprovalVsSHAUpdateRace(t *testing.T) {
	const rounds = 10
	const approversPerRound = 8

	for round := 0; round < rounds; round++ {
		srv, store := newTestServer(t, nil)
		taskID := state.TaskID(fmt.Sprintf("race-pub-%d", round))
		if _, err := store.CreateTask(state.Task{
			ID:        taskID,
			ProjectID: "fragua",
			Title:     "Concurrent SHA update vs publish approval",
			BaseSHA:   "base-0",
			DiffSHA:   "diff-sha-1",
			HeadSHA:   "head-sha-1",
		}, "seto"); err != nil {
			t.Fatalf("round %d CreateTask failed: %v", round, err)
		}

		h := srv.Handler()
		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, approversPerRound+1)

		// Concurrent goroutines issuing publish approvals against SHA-1.
		for i := 0; i < approversPerRound; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				body, _ := json.Marshal(PublishApprovalRequest{
					Approver:  fmt.Sprintf("human-%d", idx),
					ActorType: state.ActorHuman,
					DiffSHA:   "diff-sha-1",
					HeadSHA:   "head-sha-1",
					Decision:  state.DecisionApproved,
					Reason:    "concurrent approve SHA-1",
				})
				<-start
				rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/"+string(taskID)+"/approvals/publish", body, func(r *http.Request) {
					r.Header.Set(ActorHeader, fmt.Sprintf("human-%d", idx))
				})
				if rec.Code != http.StatusCreated && rec.Code != http.StatusConflict {
					errCh <- fmt.Errorf("round %d goroutine %d unexpected status %d: %s", round, idx, rec.Code, rec.Body.String())
				}
			}(i)
		}

		// Concurrent goroutine updating SHA from SHA-1 -> SHA-2.
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := store.UpdateTaskSHAs("fragua", taskID, "", "diff-sha-2", "head-sha-2", "worker"); err != nil {
				errCh <- fmt.Errorf("round %d UpdateTaskSHAs failed: %w", round, err)
			}
		}()

		close(start)
		wg.Wait()
		close(errCh)

		for err := range errCh {
			t.Fatal(err)
		}

		// CRITICAL INVARIANT: once SHA-2 has landed, HasValidPublishApproval() MUST NEVER be true for SHA-1!
		valid, err := store.HasValidPublishApproval("fragua", taskID)
		if err != nil {
			t.Fatalf("round %d HasValidPublishApproval failed: %v", round, err)
		}
		if valid {
			t.Fatalf("round %d VIOLATION: HasValidPublishApproval() is true after SHA-2 landed!", round)
		}

		status := fetchApprovalStatus(t, h, "fragua", string(taskID))
		if status.HasValidPublishApproval {
			t.Fatalf("round %d VIOLATION: HTTP approval-status reports has_valid_publish_approval=true after SHA-2 landed: %+v", round, status)
		}
		if status.DiffSHA != "diff-sha-2" || status.HeadSHA != "head-sha-2" {
			t.Fatalf("round %d unexpected final SHAs: %+v", round, status)
		}
	}
}

func TestServer_ConcurrentPlanApprovalVsPlanMutationRace(t *testing.T) {
	const rounds = 8
	const approversPerRound = 6

	h1 := state.ComputeSHA256([]byte("plan v1"))
	h2 := state.ComputeSHA256([]byte("plan v2"))

	for round := 0; round < rounds; round++ {
		srv, store := newTestServer(t, nil)
		taskID := state.TaskID(fmt.Sprintf("race-plan-%d", round))
		if _, err := store.CreateTask(state.Task{
			ID:        taskID,
			ProjectID: "fragua",
			Title:     "Concurrent plan mutation vs plan approval",
		}, "seto"); err != nil {
			t.Fatalf("round %d CreateTask failed: %v", round, err)
		}
		if _, err := store.RecordPlan("fragua", taskID, state.PlanRevision{Summary: "plan v1", ContentHash: h1}, "planner"); err != nil {
			t.Fatalf("round %d RecordPlan v1 failed: %v", round, err)
		}

		h := srv.Handler()
		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, approversPerRound+1)

		for i := 0; i < approversPerRound; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				body, _ := json.Marshal(PlanApprovalRequest{
					Approver:    fmt.Sprintf("human-%d", idx),
					ActorType:   state.ActorHuman,
					PlanVersion: 1,
					PlanHash:    h1,
					Decision:    state.DecisionApproved,
				})
				<-start
				rec := doAPIRequest(h, http.MethodPost, "/api/v1/projects/fragua/tasks/"+string(taskID)+"/approvals/plan", body, func(r *http.Request) {
					r.Header.Set(ActorHeader, fmt.Sprintf("human-%d", idx))
				})
				if rec.Code != http.StatusCreated && rec.Code != http.StatusConflict {
					errCh <- fmt.Errorf("round %d goroutine %d unexpected status %d: %s", round, idx, rec.Code, rec.Body.String())
				}
			}(i)
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := store.RecordPlan("fragua", taskID, state.PlanRevision{Summary: "plan v2", ContentHash: h2}, "planner"); err != nil {
				errCh <- fmt.Errorf("round %d RecordPlan v2 failed: %w", round, err)
			}
		}()

		close(start)
		wg.Wait()
		close(errCh)

		for err := range errCh {
			t.Fatal(err)
		}

		// Once plan v2 has landed, HasValidPlanApproval() MUST NEVER be true for v1!
		valid, err := store.HasValidPlanApproval("fragua", taskID)
		if err != nil {
			t.Fatalf("round %d HasValidPlanApproval failed: %v", round, err)
		}
		if valid {
			t.Fatalf("round %d VIOLATION: HasValidPlanApproval() is true after plan v2 landed!", round)
		}
	}
}
