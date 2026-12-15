package resiliencetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/publisher"
	"github.com/g-latam/fragua/internal/recovery"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
	"github.com/g-latam/fragua/internal/worker"
)

// TestSuite1_ModelFailures covers SH0-12 / SMA-167 Acceptance Criterion 1:
// HTTP 429 (R1), HTTP 500/502/503 (R2), malformed/disallowed tool calls (R3), and API
// timeouts (R4) exercised end-to-end through the real stack:
// offline net.Pipe httptest.Server -> openai.Adapter -> model.GuardedClient -> worker.Worker.
func TestSuite1_ModelFailures(t *testing.T) {
	t.Parallel()
	t.Run("R1_HTTP429RateLimitedNoInfiniteRetries", func(t *testing.T) {
		var httpHits atomic.Int32
		srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits.Add(1)
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded for ` + TestAPIKey + `"}}`))
		}))

		store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		projectID := state.ProjectID("proj-r1")
		taskID := state.TaskID("task-r1-429")
		SeedApprovedPlanTask(t, store, projectID, taskID)

		collector := telemetry.NewCollector()
		sb := NewRecordingSandbox(nil, nil)
		client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), nil, 5*time.Second)

		w, err := worker.New(worker.Config{
			Owner:       "sh0-12-worker",
			Store:       store,
			Sandbox:     sb,
			ModelClient: client,
			Telemetry:   collector,
		})
		if err != nil {
			t.Fatalf("worker.New: %v", err)
		}

		ws := t.TempDir()
		WriteFile(t, filepath.Join(ws, "README.md"), "# Resilience test\n")

		res, runErr := w.Run(context.Background(), worker.RunRequest{
			ProjectID:     projectID,
			TaskID:        taskID,
			WorkspaceRoot: ws,
			Model:         TestModelName,
			Prompt:        "Inspect README.md",
		})
		if !errors.Is(runErr, model.ErrRateLimited) {
			t.Fatalf("Run() err = %v, want model.ErrRateLimited", runErr)
		}
		if strings.Contains(runErr.Error(), TestAPIKey) {
			t.Fatalf("error message leaked API key: %q", runErr.Error())
		}
		if got := httpHits.Load(); got != 1 {
			t.Fatalf("HTTP hits = %d, want exactly 1 (zero infinite retries)", got)
		}
		if res.ExecutionStatus != state.ExecutionFailed {
			t.Fatalf("ExecutionStatus = %q, want %q", res.ExecutionStatus, state.ExecutionFailed)
		}
		if sb.PrepareCount() != 1 || sb.CleanupCount() != 1 || sb.ExecCount() != 0 {
			t.Fatalf("sandbox lifecycle mismatch: prepare=%d cleanup=%d exec=%d", sb.PrepareCount(), sb.CleanupCount(), sb.ExecCount())
		}

		task, err := store.GetTask(projectID, taskID)
		if err != nil {
			t.Fatalf("GetTask: %v", err)
		}
		if task.ExecutionStatus != state.ExecutionFailed || len(task.Attempts) != 1 || task.Attempts[0].ExecutionStatus != state.ExecutionFailed {
			t.Fatalf("persisted task state mismatch: status=%q attempts=%+v", task.ExecutionStatus, task.Attempts)
		}
		if active, err := store.IsLeaseActive(projectID, taskID); err != nil || active {
			t.Fatalf("lease must be released after failure: active=%v err=%v", active, err)
		}

		snap := client.Ledger().Snapshot()
		if snap.TotalCalls != 1 || snap.FailedCalls != 1 || snap.SuccessfulCalls != 0 {
			t.Fatalf("model ledger mismatch: %+v", snap)
		}

		teleRec, ok := collector.GetTask(string(taskID))
		if !ok {
			t.Fatalf("telemetry record missing for %q", taskID)
		}
		if teleRec.Attempts != 1 || teleRec.FailedAttempts != 1 || teleRec.ModelCalls != 1 || teleRec.FailedModelCalls != 1 {
			t.Fatalf("telemetry record mismatch: %+v", teleRec)
		}
	})

	t.Run("R2_HTTP5xxProviderUnavailableBoundedFailure", func(t *testing.T) {
		cases := []struct {
			name       string
			statusCode int
			body       string
		}{
			{name: "http_500", statusCode: http.StatusInternalServerError, body: `{"error":{"message":"internal server error"}}`},
			{name: "http_502", statusCode: http.StatusBadGateway, body: `<html>bad gateway</html>`},
			{name: "http_503", statusCode: http.StatusServiceUnavailable, body: `service unavailable`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var httpHits atomic.Int32
				srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					httpHits.Add(1)
					w.WriteHeader(tc.statusCode)
					_, _ = w.Write([]byte(tc.body))
				}))

				store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
				if err != nil {
					t.Fatalf("NewFileStore: %v", err)
				}
				projectID := state.ProjectID("proj-r2")
				taskID := state.TaskID("task-" + tc.name)
				SeedApprovedPlanTask(t, store, projectID, taskID)

				collector := telemetry.NewCollector()
				sb := NewRecordingSandbox(nil, nil)
				client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), nil, 5*time.Second)

				w, err := worker.New(worker.Config{
					Owner:       "sh0-12-worker",
					Store:       store,
					Sandbox:     sb,
					ModelClient: client,
					Telemetry:   collector,
				})
				if err != nil {
					t.Fatalf("worker.New: %v", err)
				}

				res, runErr := w.Run(context.Background(), worker.RunRequest{
					ProjectID:     projectID,
					TaskID:        taskID,
					WorkspaceRoot: t.TempDir(),
					Model:         TestModelName,
					Prompt:        "Run task",
				})
				if !errors.Is(runErr, model.ErrProviderUnavailable) {
					t.Fatalf("HTTP %d err = %v, want model.ErrProviderUnavailable", tc.statusCode, runErr)
				}
				if got := httpHits.Load(); got != 1 {
					t.Fatalf("HTTP %d hits = %d, want exactly 1 (zero retries)", tc.statusCode, got)
				}
				if res.ExecutionStatus != state.ExecutionFailed {
					t.Fatalf("ExecutionStatus = %q, want %q", res.ExecutionStatus, state.ExecutionFailed)
				}
				if sb.CleanupCount() != 1 {
					t.Fatalf("CleanupCount = %d, want 1", sb.CleanupCount())
				}

				task, err := store.GetTask(projectID, taskID)
				if err != nil {
					t.Fatalf("GetTask: %v", err)
				}
				if task.ExecutionStatus != state.ExecutionFailed || len(task.Attempts) != 1 {
					t.Fatalf("persisted task mismatch: status=%q attempts=%d", task.ExecutionStatus, len(task.Attempts))
				}

				snap := client.Ledger().Snapshot()
				if snap.TotalCalls != 1 || snap.FailedCalls != 1 || snap.SuccessfulCalls != 0 {
					t.Fatalf("ledger mismatch: %+v", snap)
				}

				teleRec, ok := collector.GetTask(string(taskID))
				if !ok || teleRec.FailedAttempts != 1 || teleRec.FailedModelCalls != 1 {
					t.Fatalf("telemetry mismatch: ok=%v rec=%+v", ok, teleRec)
				}
			})
		}
	})

	t.Run("R3_MalformedAndDisallowedToolCalls", func(t *testing.T) {
		cases := []struct {
			name            string
			toolName        string
			rawArgs         string
			wantErrs        []error
			wantLedgerFails int
		}{
			{
				name:            "malformed_json_arguments",
				toolName:        worker.ToolReadFile,
				rawArgs:         `{"path":"README.md"`,
				wantErrs:        []error{model.ErrInvalidToolCall, worker.ErrToolDisallowed},
				wantLedgerFails: 1,
			},
			{
				name:            "non_object_json_arguments",
				toolName:        worker.ToolReadFile,
				rawArgs:         `["README.md"]`,
				wantErrs:        []error{model.ErrInvalidToolCall, worker.ErrToolDisallowed},
				wantLedgerFails: 1,
			},
			{
				name:            "unknown_invented_tool",
				toolName:        "delete_host_filesystem",
				rawArgs:         `{"target":"/"}`,
				wantErrs:        []error{model.ErrInvalidToolCall, worker.ErrToolDisallowed},
				wantLedgerFails: 1,
			},
			{
				name:            "missing_required_parameter",
				toolName:        worker.ToolReadFile,
				rawArgs:         `{}`,
				wantErrs:        []error{model.ErrInvalidToolCall, worker.ErrToolDisallowed},
				wantLedgerFails: 1,
			},
			{
				name:            "disallowed_shell_command_in_run_command",
				toolName:        worker.ToolRunCommand,
				rawArgs:         `{"command":"bash","args":["-c","rm -rf /"]}`,
				wantErrs:        []error{worker.ErrToolDisallowed},
				wantLedgerFails: 0, // schema valid at model layer; rejected by worker.ToolExecutor policy
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var httpHits atomic.Int32
				srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					httpHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(OpenAIToolCallResponseJSON(t, "chatcmpl-"+tc.name, "call-1", tc.toolName, tc.rawArgs, 120, 35))
				}))

				store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
				if err != nil {
					t.Fatalf("NewFileStore: %v", err)
				}
				projectID := state.ProjectID("proj-r3")
				taskID := state.TaskID("task-" + tc.name)
				SeedApprovedPlanTask(t, store, projectID, taskID)

				collector := telemetry.NewCollector()
				sb := NewRecordingSandbox(nil, nil)
				client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), nil, 5*time.Second)

				w, err := worker.New(worker.Config{
					Owner:       "sh0-12-worker",
					Store:       store,
					Sandbox:     sb,
					ModelClient: client,
					Telemetry:   collector,
				})
				if err != nil {
					t.Fatalf("worker.New: %v", err)
				}

				res, runErr := w.Run(context.Background(), worker.RunRequest{
					ProjectID:     projectID,
					TaskID:        taskID,
					WorkspaceRoot: t.TempDir(),
					Model:         TestModelName,
					Prompt:        "Execute tool call",
				})
				for _, want := range tc.wantErrs {
					if !errors.Is(runErr, want) {
						t.Fatalf("%s err = %v, want errors.Is(_, %v)", tc.name, runErr, want)
					}
				}
				if got := httpHits.Load(); got != 1 {
					t.Fatalf("%s HTTP hits = %d, want 1", tc.name, got)
				}
				if sb.ExecCount() != 0 {
					t.Fatalf("%s sandbox ExecCount = %d, want 0", tc.name, sb.ExecCount())
				}
				if sb.CleanupCount() != 1 {
					t.Fatalf("%s sandbox CleanupCount = %d, want 1", tc.name, sb.CleanupCount())
				}
				if res.ExecutionStatus != state.ExecutionFailed || res.ToolCallsExecuted != 0 {
					t.Fatalf("%s result mismatch: status=%q executed=%d", tc.name, res.ExecutionStatus, res.ToolCallsExecuted)
				}

				snap := client.Ledger().Snapshot()
				if snap.TotalCalls != 1 || snap.FailedCalls != tc.wantLedgerFails {
					t.Fatalf("%s ledger mismatch: %+v", tc.name, snap)
				}

				teleRec, ok := collector.GetTask(string(taskID))
				if !ok || teleRec.Attempts != 1 || teleRec.FailedAttempts != 1 || teleRec.ModelCalls != 1 {
					t.Fatalf("%s telemetry mismatch: ok=%v rec=%+v", tc.name, ok, teleRec)
				}
			})
		}
	})

	t.Run("R4_APITimeoutsBoundedAndRecorded", func(t *testing.T) {
		t.Run("http_client_timeout_maps_to_ErrTimeout", func(t *testing.T) {
			var httpHits atomic.Int32
			unblock := make(chan struct{})
			srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				httpHits.Add(1)
				select {
				case <-r.Context().Done():
				case <-unblock:
				}
			}))
			t.Cleanup(func() { close(unblock) })

			store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
			if err != nil {
				t.Fatalf("NewFileStore: %v", err)
			}
			projectID := state.ProjectID("proj-r4")
			taskID := state.TaskID("task-r4-http-timeout")
			SeedApprovedPlanTask(t, store, projectID, taskID)

			collector := telemetry.NewCollector()
			sb := NewRecordingSandbox(nil, nil)
			client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), nil, 40*time.Millisecond)

			w, err := worker.New(worker.Config{
				Owner:       "sh0-12-worker",
				Store:       store,
				Sandbox:     sb,
				ModelClient: client,
				Telemetry:   collector,
			})
			if err != nil {
				t.Fatalf("worker.New: %v", err)
			}

			res, runErr := w.Run(context.Background(), worker.RunRequest{
				ProjectID:     projectID,
				TaskID:        taskID,
				WorkspaceRoot: t.TempDir(),
				Model:         TestModelName,
				Prompt:        "Slow provider call",
			})
			if !errors.Is(runErr, model.ErrTimeout) {
				t.Fatalf("err = %v, want model.ErrTimeout", runErr)
			}
			if got := httpHits.Load(); got != 1 {
				t.Fatalf("HTTP hits = %d, want 1", got)
			}
			if res.ExecutionStatus != state.ExecutionFailed {
				t.Fatalf("ExecutionStatus = %q, want %q", res.ExecutionStatus, state.ExecutionFailed)
			}
			if sb.CleanupCount() != 1 {
				t.Fatalf("CleanupCount = %d, want 1", sb.CleanupCount())
			}

			snap := client.Ledger().Snapshot()
			if snap.TotalCalls != 1 || snap.FailedCalls != 1 {
				t.Fatalf("ledger mismatch: %+v", snap)
			}
			teleRec, ok := collector.GetTask(string(taskID))
			if !ok || teleRec.FailedAttempts != 1 || teleRec.FailedModelCalls != 1 {
				t.Fatalf("telemetry mismatch: ok=%v rec=%+v", ok, teleRec)
			}
		})

		t.Run("caller_context_deadline_exceeded_marks_interrupted", func(t *testing.T) {
			var httpHits atomic.Int32
			ctx, expireDeadline := NewTriggeredDeadlineContext()
			unblock := make(chan struct{})
			srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				httpHits.Add(1)
				expireDeadline()
				select {
				case <-r.Context().Done():
				case <-unblock:
				}
			}))
			t.Cleanup(func() { close(unblock) })

			store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
			if err != nil {
				t.Fatalf("NewFileStore: %v", err)
			}
			projectID := state.ProjectID("proj-r4")
			taskID := state.TaskID("task-r4-ctx-deadline")
			SeedApprovedPlanTask(t, store, projectID, taskID)

			collector := telemetry.NewCollector()
			sb := NewRecordingSandbox(nil, nil)
			client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), nil, 5*time.Second)

			w, err := worker.New(worker.Config{
				Owner:       "sh0-12-worker",
				Store:       store,
				Sandbox:     sb,
				ModelClient: client,
				Telemetry:   collector,
			})
			if err != nil {
				t.Fatalf("worker.New: %v", err)
			}

			res, runErr := w.Run(ctx, worker.RunRequest{
				ProjectID:     projectID,
				TaskID:        taskID,
				WorkspaceRoot: t.TempDir(),
				Model:         TestModelName,
				Prompt:        "Caller deadline expires",
			})
			if !errors.Is(runErr, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want context.DeadlineExceeded", runErr)
			}
			if got := httpHits.Load(); got != 1 {
				t.Fatalf("HTTP hits = %d, want 1", got)
			}
			if res.ExecutionStatus != state.ExecutionInterrupted {
				t.Fatalf("ExecutionStatus = %q, want %q", res.ExecutionStatus, state.ExecutionInterrupted)
			}
			if sb.CleanupCount() != 1 {
				t.Fatalf("CleanupCount = %d, want 1", sb.CleanupCount())
			}

			task, err := store.GetTask(projectID, taskID)
			if err != nil {
				t.Fatalf("GetTask: %v", err)
			}
			if task.ExecutionStatus != state.ExecutionInterrupted {
				t.Fatalf("persisted status = %q, want %q", task.ExecutionStatus, state.ExecutionInterrupted)
			}
			if active, err := store.IsLeaseActive(projectID, taskID); err != nil || active {
				t.Fatalf("lease must be released: active=%v err=%v", active, err)
			}
		})
	})
}

// TestSuite2_ResourceLimitsDiskFullAndTimeouts covers SH0-12 / SMA-167 Acceptance Criterion 2:
// disk-full / ENOSPC write failures (R5), sandbox artifact transfer & VM policy caps (R6),
// sandbox command execution timeout (R7), and worker/model step, token, wall-time, and USD caps (R8).
func TestSuite2_ResourceLimitsDiskFullAndTimeouts(t *testing.T) {
	t.Parallel()
	t.Run("R5_DiskFullENOSPCAndWriteFailuresGuaranteeCleanup", func(t *testing.T) {
		t.Run("enospc_during_sandbox_exec_cleans_up_lima_runner", func(t *testing.T) {
			var httpHits atomic.Int32
			srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				httpHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(OpenAIToolCallResponseJSON(
					t, "chatcmpl-enospc", "call-enospc",
					worker.ToolRunCommand, `{"command":"go","args":["test","./..."]}`,
					100, 25,
				))
			}))

			limaExec := NewFakeLimaExecutor(func(ctx context.Context, req sandbox.CommandRequest) (sandbox.CommandResult, error) {
				return sandbox.CommandResult{
					Stderr:   "write /work/build.out: no space left on device",
					ExitCode: -1,
				}, fmt.Errorf("sandbox write artifact: %w", syscall.ENOSPC)
			})
			runner, err := sandbox.NewLimaRunner(sandbox.LimaRunnerConfig{
				FactoryCtlPath: "/usr/local/bin/fake-factoryctl",
				ManifestPath:   RepoManifestPath(t),
				InstanceName:   "fragua-resilience-r5",
				LimaHome:       filepath.Join(t.TempDir(), "lima-home"),
				Executor:       limaExec,
			})
			if err != nil {
				t.Fatalf("NewLimaRunner: %v", err)
			}

			store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
			if err != nil {
				t.Fatalf("NewFileStore: %v", err)
			}
			projectID := state.ProjectID("proj-r5")
			taskID := state.TaskID("task-r5-enospc")
			SeedApprovedPlanTask(t, store, projectID, taskID)

			ws := t.TempDir()
			WriteFile(t, filepath.Join(ws, "main.go"), "package main\n")

			client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), nil, 5*time.Second)
			w, err := worker.New(worker.Config{
				Owner:       "sh0-12-worker",
				Store:       store,
				Sandbox:     runner,
				ModelClient: client,
			})
			if err != nil {
				t.Fatalf("worker.New: %v", err)
			}

			res, runErr := w.Run(context.Background(), worker.RunRequest{
				ProjectID:     projectID,
				TaskID:        taskID,
				WorkspaceRoot: ws,
				Model:         TestModelName,
				Prompt:        "Run tests",
			})
			if !errors.Is(runErr, syscall.ENOSPC) {
				t.Fatalf("Run() err = %v, want syscall.ENOSPC", runErr)
			}
			if res.ExecutionStatus != state.ExecutionInterrupted {
				t.Fatalf("ExecutionStatus = %q, want %q", res.ExecutionStatus, state.ExecutionInterrupted)
			}
			if got := httpHits.Load(); got != 1 {
				t.Fatalf("HTTP hits = %d, want 1", got)
			}
			// PrepareTask calls reset-ephemeral once, and deferred Cleanup MUST call reset-ephemeral a second time.
			if resets := limaExec.SubcommandCount("reset-ephemeral"); resets != 2 {
				t.Fatalf("reset-ephemeral count = %d, want 2 (prepare + guaranteed cleanup)", resets)
			}

			// Verify LimaRunner slot was cleanly released by preparing & cleaning up a follow-up task.
			prep, err := runner.PrepareTask(context.Background(), sandbox.TaskPrepareRequest{
				TaskID:       "task-r5-followup",
				WorkspaceSrc: ws,
			})
			if err != nil {
				t.Fatalf("LimaRunner slot leaked after ENOSPC failure: %v", err)
			}
			if err := runner.Cleanup(context.Background(), "task-r5-followup"); err != nil {
				t.Fatalf("follow-up Cleanup: %v", err)
			}
			if _, statErr := os.Stat(prep.StagingDir); !os.IsNotExist(statErr) {
				t.Fatalf("auto staging dir %q was not removed on Cleanup: statErr=%v", prep.StagingDir, statErr)
			}
		})

		t.Run("write_file_quota_and_readonly_dir_and_enospc_writer", func(t *testing.T) {
			// 1. Custom failing io.Writer returning syscall.ENOSPC at exact byte quota.
			enospcWriter := &FailingENOSPCWriter{Limit: 32}
			written, copyErr := io.Copy(enospcWriter, bytes.NewReader(bytes.Repeat([]byte("A"), 128)))
			if !errors.Is(copyErr, syscall.ENOSPC) {
				t.Fatalf("FailingENOSPCWriter err = %v, want syscall.ENOSPC", copyErr)
			}
			if written != 32 {
				t.Fatalf("FailingENOSPCWriter written = %d, want 32", written)
			}

			// 2. Worker MaxWriteBytes quota exceeded terminates cleanly and runs sandbox Cleanup.
			srvQuota := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				bigPayload := strings.Repeat("x", 128)
				_, _ = w.Write(OpenAIToolCallResponseJSON(
					t, "chatcmpl-quota", "call-quota",
					worker.ToolWriteFile, fmt.Sprintf(`{"path":"out.txt","content":%q}`, bigPayload),
					60, 40,
				))
			}))
			store1, _ := state.NewFileStore(t.TempDir())
			SeedApprovedPlanTask(t, store1, "proj-r5q", "task-quota")
			sb1 := NewRecordingSandbox(nil, nil)
			ws1 := t.TempDir()
			w1, err := worker.New(worker.Config{
				Owner:       "sh0-12-worker",
				Store:       store1,
				Sandbox:     sb1,
				ModelClient: NewOfflineOpenAIClient(t, srvQuota, model.DefaultBudgetPolicy(), nil, 5*time.Second),
				ToolConfig:  worker.ToolConfig{MaxWriteBytes: 64},
			})
			if err != nil {
				t.Fatalf("worker.New: %v", err)
			}
			res1, err1 := w1.Run(context.Background(), worker.RunRequest{
				ProjectID:     "proj-r5q",
				TaskID:        "task-quota",
				WorkspaceRoot: ws1,
				Model:         TestModelName,
				Prompt:        "Write oversized file",
			})
			if !errors.Is(err1, worker.ErrToolDisallowed) || !errors.Is(err1, sandbox.ErrTransferRejected) {
				t.Fatalf("MaxWriteBytes err = %v, want ErrToolDisallowed wrapping ErrTransferRejected", err1)
			}
			if res1.ExecutionStatus != state.ExecutionFailed || sb1.CleanupCount() != 1 {
				t.Fatalf("unexpected quota result: status=%q cleanup=%d", res1.ExecutionStatus, sb1.CleanupCount())
			}
			AssertNoTempFilesRemaining(t, ws1, ".fragua-write-", ".tmp-")

			// 3. Non-writable workspace subdirectory simulates atomicWriteWorkspaceFile failure:
			//    clear error, zero leaked temp files, task interrupted (never completed), Cleanup guaranteed.
			srvRO := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(OpenAIToolCallResponseJSON(
					t, "chatcmpl-ro", "call-ro",
					worker.ToolWriteFile, `{"path":"locked/data.txt","content":"hello"}`,
					50, 20,
				))
			}))
			wsRO := t.TempDir()
			lockedDir := filepath.Join(wsRO, "locked")
			if err := os.MkdirAll(lockedDir, 0o700); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.Chmod(lockedDir, 0o500); err != nil {
				t.Fatalf("Chmod(0500): %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })

			store2, _ := state.NewFileStore(t.TempDir())
			SeedApprovedPlanTask(t, store2, "proj-r5ro", "task-ro")
			sb2 := NewRecordingSandbox(nil, nil)
			w2, err := worker.New(worker.Config{
				Owner:       "sh0-12-worker",
				Store:       store2,
				Sandbox:     sb2,
				ModelClient: NewOfflineOpenAIClient(t, srvRO, model.DefaultBudgetPolicy(), nil, 5*time.Second),
			})
			if err != nil {
				t.Fatalf("worker.New: %v", err)
			}
			res2, err2 := w2.Run(context.Background(), worker.RunRequest{
				ProjectID:     "proj-r5ro",
				TaskID:        "task-ro",
				WorkspaceRoot: wsRO,
				Model:         TestModelName,
				Prompt:        "Write into read-only directory",
			})
			if err2 == nil {
				t.Fatalf("expected write error into read-only dir, got nil")
			}
			if res2.ExecutionStatus != state.ExecutionInterrupted {
				t.Fatalf("ExecutionStatus = %q, want %q", res2.ExecutionStatus, state.ExecutionInterrupted)
			}
			if sb2.CleanupCount() != 1 {
				t.Fatalf("CleanupCount = %d, want 1", sb2.CleanupCount())
			}
			AssertNoTempFilesRemaining(t, lockedDir, ".fragua-write-", ".tmp-")
		})
	})

	t.Run("R6_SandboxTransferCapsAndVMResourceCeilings", func(t *testing.T) {
		limaExec := NewFakeLimaExecutor(nil)
		runner, err := sandbox.NewLimaRunner(sandbox.LimaRunnerConfig{
			FactoryCtlPath: "/usr/local/bin/fake-factoryctl",
			ManifestPath:   RepoManifestPath(t),
			InstanceName:   "fragua-resilience-r6",
			LimaHome:       filepath.Join(t.TempDir(), "lima-home"),
			TransferLimits: sandbox.TransferLimits{
				MaxFileBytes:  64,
				MaxTotalBytes: 128,
				MaxFiles:      3,
				AllowSymlinks: false,
			},
			Executor: limaExec,
		})
		if err != nil {
			t.Fatalf("NewLimaRunner: %v", err)
		}

		// Case 1: Single file exceeds MaxFileBytes (100 > 64).
		wsFileCap := t.TempDir()
		WriteFile(t, filepath.Join(wsFileCap, "big.txt"), strings.Repeat("b", 100))
		if _, err := runner.PrepareTask(context.Background(), sandbox.TaskPrepareRequest{
			TaskID:       "task-r6-file-cap",
			WorkspaceSrc: wsFileCap,
		}); !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("oversized file err = %v, want sandbox.ErrTransferRejected", err)
		}

		// Case 2: Aggregate total bytes exceeds MaxTotalBytes (3 * 50 = 150 > 128).
		wsTotalCap := t.TempDir()
		for i := 1; i <= 3; i++ {
			WriteFile(t, filepath.Join(wsTotalCap, fmt.Sprintf("f%d.txt", i)), strings.Repeat("t", 50))
		}
		if _, err := runner.PrepareTask(context.Background(), sandbox.TaskPrepareRequest{
			TaskID:       "task-r6-total-cap",
			WorkspaceSrc: wsTotalCap,
		}); !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("total bytes err = %v, want sandbox.ErrTransferRejected", err)
		}

		// Case 3: File count exceeds MaxFiles (4 > 3).
		wsCountCap := t.TempDir()
		for i := 1; i <= 4; i++ {
			WriteFile(t, filepath.Join(wsCountCap, fmt.Sprintf("c%d.txt", i)), "ok")
		}
		if _, err := runner.PrepareTask(context.Background(), sandbox.TaskPrepareRequest{
			TaskID:       "task-r6-count-cap",
			WorkspaceSrc: wsCountCap,
		}); !errors.Is(err, sandbox.ErrTransferRejected) {
			t.Fatalf("file count err = %v, want sandbox.ErrTransferRejected", err)
		}

		// Verify rollback released the concurrency=1 slot cleanly by preparing and cleaning up a valid workspace.
		wsValid := t.TempDir()
		WriteFile(t, filepath.Join(wsValid, "ok.txt"), "small")
		prep, err := runner.PrepareTask(context.Background(), sandbox.TaskPrepareRequest{
			TaskID:       "task-r6-valid",
			WorkspaceSrc: wsValid,
		})
		if err != nil {
			t.Fatalf("PrepareTask(valid) failed after rollbacks: %v", err)
		}
		if err := runner.Cleanup(context.Background(), "task-r6-valid"); err != nil {
			t.Fatalf("Cleanup(valid): %v", err)
		}
		if _, statErr := os.Stat(prep.StagingDir); !os.IsNotExist(statErr) {
			t.Fatalf("staging dir %q leaked after Cleanup", prep.StagingDir)
		}

		// Verify static Lima VM policy rejects over-allocated CPU, memory, and disk ceilings.
		baseManifest, err := os.ReadFile(RepoManifestPath(t))
		if err != nil {
			t.Fatalf("read factory.yaml: %v", err)
		}
		if err := sandbox.ValidateLimaManifest(baseManifest); err != nil {
			t.Fatalf("baseline factory.yaml must pass validation: %v", err)
		}
		mutations := []struct {
			name string
			old  string
			new  string
		}{
			{name: "excess_cpus", old: "cpus: 4", new: "cpus: 8"},
			{name: "excess_memory", old: `memory: "6GiB"`, new: `memory: "16GiB"`},
			{name: "excess_disk", old: `disk: "40GiB"`, new: `disk: "80GiB"`},
		}
		for _, m := range mutations {
			mutated := strings.Replace(string(baseManifest), m.old, m.new, 1)
			if mutated == string(baseManifest) {
				t.Fatalf("mutation %s did not match %q in factory.yaml", m.name, m.old)
			}
			if err := sandbox.ValidateLimaManifest([]byte(mutated)); err == nil {
				t.Fatalf("ValidateLimaManifest(%s) unexpectedly passed", m.name)
			}
		}
	})

	t.Run("R7_SandboxCommandTimeoutKillsAndCleansUp", func(t *testing.T) {
		srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(OpenAIToolCallResponseJSON(
				t, "chatcmpl-cmd-timeout", "call-cmd-timeout",
				worker.ToolRunCommand, `{"command":"go","args":["test","./..."]}`,
				90, 20,
			))
		}))

		limaExec := NewFakeLimaExecutor(func(ctx context.Context, req sandbox.CommandRequest) (sandbox.CommandResult, error) {
			select {
			case <-ctx.Done():
				return sandbox.CommandResult{ExitCode: -1, Stderr: "killed by timeout"}, ctx.Err()
			case <-time.After(5 * time.Second):
				return sandbox.CommandResult{ExitCode: 0}, nil
			}
		})
		runner, err := sandbox.NewLimaRunner(sandbox.LimaRunnerConfig{
			FactoryCtlPath: "/usr/local/bin/fake-factoryctl",
			ManifestPath:   RepoManifestPath(t),
			InstanceName:   "fragua-resilience-r7",
			LimaHome:       filepath.Join(t.TempDir(), "lima-home"),
			Executor:       limaExec,
		})
		if err != nil {
			t.Fatalf("NewLimaRunner: %v", err)
		}

		store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		projectID := state.ProjectID("proj-r7")
		taskID := state.TaskID("task-r7-cmd-timeout")
		SeedApprovedPlanTask(t, store, projectID, taskID)

		ws := t.TempDir()
		WriteFile(t, filepath.Join(ws, "app.go"), "package app\n")

		client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), nil, 5*time.Second)
		w, err := worker.New(worker.Config{
			Owner:       "sh0-12-worker",
			Store:       store,
			Sandbox:     runner,
			ModelClient: client,
			ToolConfig: worker.ToolConfig{
				CommandTimeout: 40 * time.Millisecond,
			},
		})
		if err != nil {
			t.Fatalf("worker.New: %v", err)
		}

		started := time.Now()
		res, runErr := w.Run(context.Background(), worker.RunRequest{
			ProjectID:     projectID,
			TaskID:        taskID,
			WorkspaceRoot: ws,
			Model:         TestModelName,
			Prompt:        "Run hanging test command",
		})
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("command timeout took too long: %s", elapsed)
		}
		if !errors.Is(runErr, context.DeadlineExceeded) {
			t.Fatalf("Run() err = %v, want context.DeadlineExceeded", runErr)
		}
		if res.ExecutionStatus != state.ExecutionInterrupted {
			t.Fatalf("ExecutionStatus = %q, want %q", res.ExecutionStatus, state.ExecutionInterrupted)
		}
		if resets := limaExec.SubcommandCount("reset-ephemeral"); resets != 2 {
			t.Fatalf("reset-ephemeral count = %d, want 2 (prepare + guaranteed cleanup)", resets)
		}

		// Side-effecting run_command interrupted mid-flight MUST remain OutcomeUnknown.
		task, err := store.GetTask(projectID, taskID)
		if err != nil {
			t.Fatalf("GetTask: %v", err)
		}
		if len(task.Attempts) != 1 || !task.Attempts[0].HasUnresolvedUncertainOps() {
			t.Fatalf("expected unresolved uncertain op after timed-out run_command, got %+v", task.Attempts)
		}

		// Confirm LimaRunner slot is free after guaranteed cleanup.
		if _, err := runner.PrepareTask(context.Background(), sandbox.TaskPrepareRequest{TaskID: "task-r7-next"}); err != nil {
			t.Fatalf("LimaRunner slot remained busy after command timeout cleanup: %v", err)
		}
		_ = runner.Cleanup(context.Background(), "task-r7-next")
	})

	t.Run("R8_WorkerStepTokenWallTimeAndUSDBudgetCaps", func(t *testing.T) {
		t.Run("max_steps_exceeded", func(t *testing.T) {
			var httpHits atomic.Int32
			srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := httpHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(OpenAIToolCallResponseJSON(
					t, fmt.Sprintf("chatcmpl-step-%d", n), fmt.Sprintf("call-%d", n),
					worker.ToolListFiles, `{"path":"."}`, 40, 10,
				))
			}))

			store, _ := state.NewFileStore(t.TempDir())
			SeedApprovedPlanTask(t, store, "proj-r8", "task-steps")
			sb := NewRecordingSandbox(nil, nil)
			client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), nil, 5*time.Second)

			w, err := worker.New(worker.Config{
				Owner:       "sh0-12-worker",
				Store:       store,
				Sandbox:     sb,
				ModelClient: client,
				Budget:      worker.RunBudget{MaxSteps: 2},
			})
			if err != nil {
				t.Fatalf("worker.New: %v", err)
			}

			res, runErr := w.Run(context.Background(), worker.RunRequest{
				ProjectID:     "proj-r8",
				TaskID:        "task-steps",
				WorkspaceRoot: t.TempDir(),
				Model:         TestModelName,
				Prompt:        "Loop forever",
			})
			if !errors.Is(runErr, worker.ErrBudgetStepsExceeded) {
				t.Fatalf("err = %v, want ErrBudgetStepsExceeded", runErr)
			}
			if got := httpHits.Load(); got != 2 {
				t.Fatalf("HTTP hits = %d, want 2", got)
			}
			if res.Steps != 2 || res.ExecutionStatus != state.ExecutionFailed || sb.CleanupCount() != 1 {
				t.Fatalf("unexpected step-cap state: steps=%d status=%q cleanup=%d", res.Steps, res.ExecutionStatus, sb.CleanupCount())
			}
		})

		t.Run("max_total_tokens_exceeded", func(t *testing.T) {
			var httpHits atomic.Int32
			srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				httpHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(OpenAIStopResponseJSON(t, "chatcmpl-tok", "done", 250, 100))
			}))

			store, _ := state.NewFileStore(t.TempDir())
			SeedApprovedPlanTask(t, store, "proj-r8", "task-tokens")
			sb := NewRecordingSandbox(nil, nil)
			client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), nil, 5*time.Second)

			w, err := worker.New(worker.Config{
				Owner:       "sh0-12-worker",
				Store:       store,
				Sandbox:     sb,
				ModelClient: client,
				Budget:      worker.RunBudget{MaxTotalTokens: 300},
			})
			if err != nil {
				t.Fatalf("worker.New: %v", err)
			}

			res, runErr := w.Run(context.Background(), worker.RunRequest{
				ProjectID:     "proj-r8",
				TaskID:        "task-tokens",
				WorkspaceRoot: t.TempDir(),
				Model:         TestModelName,
				Prompt:        "Exceed token budget",
			})
			if !errors.Is(runErr, worker.ErrBudgetTokensExceeded) {
				t.Fatalf("err = %v, want ErrBudgetTokensExceeded", runErr)
			}
			if got := httpHits.Load(); got != 1 {
				t.Fatalf("HTTP hits = %d, want 1", got)
			}
			if res.TotalTokens != 350 || res.ExecutionStatus != state.ExecutionFailed || sb.CleanupCount() != 1 {
				t.Fatalf("unexpected token-cap state: tokens=%d status=%q cleanup=%d", res.TotalTokens, res.ExecutionStatus, sb.CleanupCount())
			}
		})

		t.Run("max_wall_time_exceeded", func(t *testing.T) {
			clk := NewManualClock(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))
			var httpHits atomic.Int32
			srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				httpHits.Add(1)
				clk.Advance(6 * time.Second)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(OpenAIToolCallResponseJSON(
					t, "chatcmpl-wt", "call-wt",
					worker.ToolListFiles, `{"path":"."}`, 30, 10,
				))
			}))

			store, _ := state.NewFileStore(t.TempDir(), state.WithClock(clk.Now))
			SeedApprovedPlanTask(t, store, "proj-r8", "task-walltime")
			sb := NewRecordingSandbox(nil, nil)
			client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), nil, 5*time.Second)

			w, err := worker.New(worker.Config{
				Owner:       "sh0-12-worker",
				Store:       store,
				Sandbox:     sb,
				ModelClient: client,
				Clock:       clk.Now,
				Budget:      worker.RunBudget{MaxWallTime: 5 * time.Second},
			})
			if err != nil {
				t.Fatalf("worker.New: %v", err)
			}

			res, runErr := w.Run(context.Background(), worker.RunRequest{
				ProjectID:     "proj-r8",
				TaskID:        "task-walltime",
				WorkspaceRoot: t.TempDir(),
				Model:         TestModelName,
				Prompt:        "Exceed wall time budget",
			})
			if !errors.Is(runErr, worker.ErrBudgetTimeExceeded) {
				t.Fatalf("err = %v, want ErrBudgetTimeExceeded", runErr)
			}
			if got := httpHits.Load(); got != 1 {
				t.Fatalf("HTTP hits = %d, want 1", got)
			}
			if res.ExecutionStatus != state.ExecutionFailed || sb.CleanupCount() != 1 {
				t.Fatalf("unexpected wall-time state: status=%q cleanup=%d", res.ExecutionStatus, sb.CleanupCount())
			}
		})

		t.Run("usd_stage1_hard_cap_blocks_before_provider_and_telemetry_flags_cap", func(t *testing.T) {
			var httpHits atomic.Int32
			srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := httpHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				// At $50,000 / 1M tokens, 2,000 tokens = $100.00 (exact Stage 1 hard cap).
				_, _ = w.Write(OpenAIToolCallResponseJSON(
					t, fmt.Sprintf("chatcmpl-usd-%d", n), fmt.Sprintf("call-usd-%d", n),
					worker.ToolListFiles, `{"path":"."}`, 1200, 800,
				))
			}))

			pricing := model.PricingTable{
				TestModelName: {
					InputPerMillionUSD:  50_000.0,
					OutputPerMillionUSD: 50_000.0,
				},
			}
			client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), pricing, 5*time.Second)

			store, _ := state.NewFileStore(t.TempDir())
			SeedApprovedPlanTask(t, store, "proj-r8", "task-usd-cap")
			collector := telemetry.NewCollector()
			sb := NewRecordingSandbox(nil, nil)

			w, err := worker.New(worker.Config{
				Owner:       "sh0-12-worker",
				Store:       store,
				Sandbox:     sb,
				ModelClient: client,
				Telemetry:   collector,
			})
			if err != nil {
				t.Fatalf("worker.New: %v", err)
			}

			res, runErr := w.Run(context.Background(), worker.RunRequest{
				ProjectID:     "proj-r8",
				TaskID:        "task-usd-cap",
				WorkspaceRoot: t.TempDir(),
				Model:         TestModelName,
				Prompt:        "Hit Stage 1 USD hard cap",
			})
			if !errors.Is(runErr, model.ErrBudgetExceeded) {
				t.Fatalf("err = %v, want model.ErrBudgetExceeded", runErr)
			}
			// Step 2 MUST be blocked BEFORE contacting the provider (hits == 1, NOT 2).
			if got := httpHits.Load(); got != 1 {
				t.Fatalf("HTTP hits = %d, want 1 (second call must be blocked before provider)", got)
			}
			if res.ExecutionStatus != state.ExecutionFailed || sb.CleanupCount() != 1 {
				t.Fatalf("unexpected USD-cap state: status=%q cleanup=%d", res.ExecutionStatus, sb.CleanupCount())
			}

			snap := client.Ledger().Snapshot()
			if !snap.HardCapReached || snap.RemainingUSD != 0 || snap.SuccessfulCalls != 1 || snap.FailedCalls != 1 {
				t.Fatalf("model ledger mismatch: %+v", snap)
			}
			if math.Abs(float64(snap.TotalCostUSD)-100.0) > 1e-9 {
				t.Fatalf("ledger TotalCostUSD = %v, want 100.0", snap.TotalCostUSD)
			}

			budgetStatus, err := collector.EvaluateBudget(telemetry.DefaultStage1BudgetPolicy())
			if err != nil {
				t.Fatalf("EvaluateBudget: %v", err)
			}
			if budgetStatus.AlertLevel != telemetry.BudgetAlertStage1CapReached || budgetStatus.AllowNewRuns {
				t.Fatalf("telemetry budget status mismatch: %+v", budgetStatus)
			}
		})
	})
}

// TestSuite3_ConcurrentWorkersNoDuplicates covers SH0-12 / SMA-167 Acceptance Criterion 3 (part 1):
// -race-safe concurrent worker contention on the SAME project/task (R9) and on TWO tasks in
// the SAME single-concurrency project (R10), proving exactly 1 winner and zero silent duplication.
func TestSuite3_ConcurrentWorkersNoDuplicates(t *testing.T) {
	t.Parallel()
	t.Run("R9_TenConcurrentWorkersSameTaskSingleWinnerZeroDuplicates", func(t *testing.T) {
		const numWorkers = 10

		var (
			httpHits     atomic.Int32
			losersDone   atomic.Int32
			releaseOnce  sync.Once
			releaseWinCh = make(chan struct{})
		)
		releaseWinner := func() {
			releaseOnce.Do(func() { close(releaseWinCh) })
		}

		srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hit := httpHits.Add(1)
			// Hold the winning worker inside its model call until all 9 contenders have been rejected
			// by the durable lease guard (with a safety timeout to prevent any test hang).
			select {
			case <-releaseWinCh:
			case <-time.After(2 * time.Second):
			}
			w.Header().Set("Content-Type", "application/json")
			if hit == 1 {
				_, _ = w.Write(OpenAIToolCallResponseJSON(
					t, "chatcmpl-r9-1", "call-r9-write",
					worker.ToolWriteFile, `{"path":"result.txt","content":"single-winner-mutation\n"}`,
					80, 20,
				))
				return
			}
			_, _ = w.Write(OpenAIStopResponseJSON(t, "chatcmpl-r9-2", "applied cleanly once", 90, 15))
		}))

		store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		projectID := state.ProjectID("proj-r9")
		taskID := state.TaskID("task-r9-race")
		SeedApprovedPlanTask(t, store, projectID, taskID)

		ws := t.TempDir()
		collector := telemetry.NewCollector()
		sb := NewRecordingSandbox(nil, nil)
		client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), nil, 5*time.Second)

		type workerOutcome struct {
			owner string
			res   worker.RunResult
			err   error
		}
		outcomes := make([]workerOutcome, numWorkers)
		startBarrier := make(chan struct{})
		var wg sync.WaitGroup

		for i := 0; i < numWorkers; i++ {
			idx := i
			owner := fmt.Sprintf("worker-%02d", idx)
			w, err := worker.New(worker.Config{
				Owner:       owner,
				Store:       store,
				Sandbox:     sb,
				ModelClient: client,
				Telemetry:   collector,
			})
			if err != nil {
				t.Fatalf("worker.New(%s): %v", owner, err)
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startBarrier
				res, runErr := w.Run(context.Background(), worker.RunRequest{
					ProjectID:     projectID,
					TaskID:        taskID,
					WorkspaceRoot: ws,
					Model:         TestModelName,
					Prompt:        "Apply single deterministic mutation",
				})
				outcomes[idx] = workerOutcome{owner: owner, res: res, err: runErr}
				if runErr != nil {
					if losersDone.Add(1) == numWorkers-1 {
						releaseWinner()
					}
				}
			}()
		}

		close(startBarrier)
		wg.Wait()

		var winners, busyRejects int
		for _, o := range outcomes {
			if o.err == nil {
				winners++
				if o.res.ExecutionStatus != state.ExecutionCompleted {
					t.Fatalf("winner %s status = %q, want %q", o.owner, o.res.ExecutionStatus, state.ExecutionCompleted)
				}
				continue
			}
			if errors.Is(o.err, worker.ErrWorkerBusy) && errors.Is(o.err, state.ErrLeaseConflict) {
				busyRejects++
				continue
			}
			t.Fatalf("contender %s returned unexpected error: %v", o.owner, o.err)
		}

		if winners != 1 {
			t.Fatalf("winners = %d, want exactly 1", winners)
		}
		if busyRejects != numWorkers-1 {
			t.Fatalf("busyRejects = %d, want %d", busyRejects, numWorkers-1)
		}
		if got := httpHits.Load(); got != 2 {
			t.Fatalf("HTTP hits = %d, want 2 (1 write_file turn + 1 stop turn for single winner)", got)
		}
		if sb.PrepareCount() != 1 || sb.CleanupCount() != 1 {
			t.Fatalf("sandbox lifecycle mismatch: prepare=%d cleanup=%d, want 1/1", sb.PrepareCount(), sb.CleanupCount())
		}

		task, err := store.GetTask(projectID, taskID)
		if err != nil {
			t.Fatalf("GetTask: %v", err)
		}
		if task.ExecutionStatus != state.ExecutionCompleted || len(task.Attempts) != 1 {
			t.Fatalf("persisted task mismatch: status=%q attempts=%d, want completed/1", task.ExecutionStatus, len(task.Attempts))
		}
		if active, err := store.IsLeaseActive(projectID, taskID); err != nil || active {
			t.Fatalf("lease must be released after winner finishes: active=%v err=%v", active, err)
		}

		snap := client.Ledger().Snapshot()
		if snap.TotalCalls != 2 || snap.SuccessfulCalls != 2 || snap.FailedCalls != 0 {
			t.Fatalf("ledger duplication detected: %+v", snap)
		}

		teleRec, ok := collector.GetTask(string(taskID))
		if !ok || teleRec.Attempts != 1 || teleRec.FailedAttempts != 0 || teleRec.ModelCalls != 2 {
			t.Fatalf("telemetry duplication detected: ok=%v rec=%+v", ok, teleRec)
		}

		data, err := os.ReadFile(filepath.Join(ws, "result.txt"))
		if err != nil || string(data) != "single-winner-mutation\n" {
			t.Fatalf("workspace mutation mismatch: content=%q err=%v", string(data), err)
		}
	})

	t.Run("R10_EightConcurrentWorkersTwoTasksSameSingleConcurrencyProject", func(t *testing.T) {
		const numWorkers = 8

		var (
			httpHits     atomic.Int32
			losersDone   atomic.Int32
			releaseOnce  sync.Once
			releaseWinCh = make(chan struct{})
		)
		releaseWinner := func() {
			releaseOnce.Do(func() { close(releaseWinCh) })
		}

		srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits.Add(1)
			select {
			case <-releaseWinCh:
			case <-time.After(2 * time.Second):
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(OpenAIStopResponseJSON(t, "chatcmpl-r10", "completed", 50, 10))
		}))

		store, err := state.NewFileStore(t.TempDir(), state.WithProjectConcurrencyOne(true))
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		projectID := state.ProjectID("proj-r10-serial")
		taskA := state.TaskID("task-a")
		taskB := state.TaskID("task-b")
		SeedApprovedPlanTask(t, store, projectID, taskA)
		SeedApprovedPlanTask(t, store, projectID, taskB)

		collector := telemetry.NewCollector()
		sb := NewRecordingSandbox(nil, nil)
		client := NewOfflineOpenAIClient(t, srv, model.DefaultBudgetPolicy(), nil, 5*time.Second)

		type workerOutcome struct {
			taskID state.TaskID
			err    error
		}
		outcomes := make([]workerOutcome, numWorkers)
		startBarrier := make(chan struct{})
		var wg sync.WaitGroup

		for i := 0; i < numWorkers; i++ {
			idx := i
			target := taskA
			if idx%2 == 1 {
				target = taskB
			}
			owner := fmt.Sprintf("proj-worker-%02d", idx)
			w, err := worker.New(worker.Config{
				Owner:       owner,
				Store:       store,
				Sandbox:     sb,
				ModelClient: client,
				Telemetry:   collector,
			})
			if err != nil {
				t.Fatalf("worker.New: %v", err)
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startBarrier
				_, runErr := w.Run(context.Background(), worker.RunRequest{
					ProjectID:     projectID,
					TaskID:        target,
					WorkspaceRoot: t.TempDir(),
					Model:         TestModelName,
					Prompt:        "Run task " + string(target),
				})
				outcomes[idx] = workerOutcome{taskID: target, err: runErr}
				if runErr != nil {
					if losersDone.Add(1) == numWorkers-1 {
						releaseWinner()
					}
				}
			}()
		}

		close(startBarrier)
		wg.Wait()

		var winnerTask state.TaskID
		winners := 0
		busyRejects := 0
		for _, o := range outcomes {
			if o.err == nil {
				winners++
				winnerTask = o.taskID
				continue
			}
			if errors.Is(o.err, worker.ErrWorkerBusy) && errors.Is(o.err, state.ErrLeaseConflict) {
				busyRejects++
				continue
			}
			t.Fatalf("unexpected error for %s: %v", o.taskID, o.err)
		}

		if winners != 1 || busyRejects != numWorkers-1 {
			t.Fatalf("winners=%d busyRejects=%d, want 1/%d", winners, busyRejects, numWorkers-1)
		}
		if got := httpHits.Load(); got != 1 {
			t.Fatalf("HTTP hits = %d, want 1", got)
		}

		loserTask := taskB
		if winnerTask == taskB {
			loserTask = taskA
		}
		wt, err := store.GetTask(projectID, winnerTask)
		if err != nil {
			t.Fatalf("GetTask(winner): %v", err)
		}
		lt, err := store.GetTask(projectID, loserTask)
		if err != nil {
			t.Fatalf("GetTask(loser): %v", err)
		}
		if wt.ExecutionStatus != state.ExecutionCompleted || len(wt.Attempts) != 1 {
			t.Fatalf("winner task state mismatch: status=%q attempts=%d", wt.ExecutionStatus, len(wt.Attempts))
		}
		if lt.ExecutionStatus != state.ExecutionAwaitingPlanApproval || len(lt.Attempts) != 0 {
			t.Fatalf("sibling task should remain untouched: status=%q attempts=%d", lt.ExecutionStatus, len(lt.Attempts))
		}

		// After the project lease is released, the sibling task runs cleanly without contention.
		followUpWorker, err := worker.New(worker.Config{
			Owner:       "proj-worker-followup",
			Store:       store,
			Sandbox:     sb,
			ModelClient: client,
			Telemetry:   collector,
		})
		if err != nil {
			t.Fatalf("worker.New(followup): %v", err)
		}
		res, err := followUpWorker.Run(context.Background(), worker.RunRequest{
			ProjectID:     projectID,
			TaskID:        loserTask,
			WorkspaceRoot: t.TempDir(),
			Model:         TestModelName,
			Prompt:        "Now run sibling task",
		})
		if err != nil || res.ExecutionStatus != state.ExecutionCompleted {
			t.Fatalf("sibling task follow-up failed: status=%q err=%v", res.ExecutionStatus, err)
		}
	})
}

// TestSuite4_UncertainGitHubPublishAndRecovery covers SH0-12 / SMA-167 Acceptance Criterion 3 (part 2):
// uncertain GitHub PR publication on timeout (R11) and ambiguous 502/504 after server-side
// side effect (R12) over offline net.Pipe httptest, verifying OutcomeUnknown persistence,
// refusal of blind retries, Reconciler ActionEscalateHuman, and VerifyBeforeResume refusal.
func TestSuite4_UncertainGitHubPublishAndRecovery(t *testing.T) {
	t.Parallel()
	t.Run("R11_UncertainGitHubPRTimeoutAfterBranchPushEscalatesToHuman", func(t *testing.T) {
		clk := NewManualClock(time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC))
		fx := SeedPublishApprovedTask(t, clk, "proj-r11", "task-r11-timeout", true)

		var (
			httpHits            atomic.Int32
			serverSidePRCreated atomic.Int32
		)
		ctx, expireDeadline := NewTriggeredDeadlineContext()
		unblock := make(chan struct{})
		srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits.Add(1)
			// Simulate GitHub creating PR #88 server-side before response stalls past client deadline.
			serverSidePRCreated.Add(1)
			expireDeadline()
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		t.Cleanup(func() { close(unblock) })

		ghClient, err := publisher.NewHTTPGitHubClient(publisher.GitHubConfig{
			BaseURL:    srv.URL,
			Token:      TestGitHubToken,
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("NewHTTPGitHubClient: %v", err)
		}

		pusher := NewRecordingGitPusher()
		pub, err := publisher.NewPublisher(fx.Store, pusher, ghClient, publisher.WithClock(clk.Now))
		if err != nil {
			t.Fatalf("NewPublisher: %v", err)
		}

		pubReq := publisher.PublishRequest{
			ProjectID:   fx.ProjectID,
			TaskID:      fx.TaskID,
			AttemptID:   fx.AttemptID,
			TargetRepo:  "g-latam/fragua",
			HeadBranch:  "fix/r11-timeout",
			BaseBranch:  "main",
			Title:       "fix: calc Add operator",
			Body:        "Redacted summary.",
			DiffSHA:     fx.DiffSHA,
			HeadSHA:     fx.HeadSHA,
			DiffPackage: &fx.DiffPkg,
		}

		_, pubErr := pub.PublishAuthorizedPR(ctx, pubReq)
		if !errors.Is(pubErr, publisher.ErrGitHubUnavailable) || !errors.Is(pubErr, context.DeadlineExceeded) {
			t.Fatalf("PublishAuthorizedPR err = %v, want ErrGitHubUnavailable wrapping context.DeadlineExceeded", pubErr)
		}
		if strings.Contains(pubErr.Error(), TestGitHubToken) {
			t.Fatalf("error leaked GitHub token: %q", pubErr.Error())
		}
		if pusher.PushCount() != 1 || httpHits.Load() != 1 || serverSidePRCreated.Load() != 1 {
			t.Fatalf("unexpected side-effect counts: push=%d http=%d serverPR=%d, want 1/1/1",
				pusher.PushCount(), httpHits.Load(), serverSidePRCreated.Load())
		}

		// Verify state.UncertainOperation persisted as OutcomeUnknown (NOT failed or applied).
		task, err := fx.Store.GetTask(fx.ProjectID, fx.TaskID)
		if err != nil {
			t.Fatalf("GetTask: %v", err)
		}
		if len(task.Attempts) != 1 || len(task.Attempts[0].UncertainOps) != 1 {
			t.Fatalf("expected 1 uncertain op on attempt, got %+v", task.Attempts)
		}
		op := task.Attempts[0].UncertainOps[0]
		if op.ID != "publish-pr-1" || op.Kind != "publish_pr" || op.Outcome != state.OutcomeUnknown {
			t.Fatalf("unexpected uncertain op: %+v", op)
		}
		if task.CIStatus != state.CINotRun || task.AcceptanceStatus != state.AcceptancePending || len(task.Artifacts) != 0 {
			t.Fatalf("task mutated unexpectedly on uncertain publish: ci=%q acc=%q artifacts=%d",
				task.CIStatus, task.AcceptanceStatus, len(task.Artifacts))
		}

		// Blind retry of PublishAuthorizedPR MUST fail closed without pushing or calling GitHub again.
		_, retryErr := pub.PublishAuthorizedPR(context.Background(), pubReq)
		if !errors.Is(retryErr, publisher.ErrPublishReconciliationRequired) || !errors.Is(retryErr, state.ErrUnresolvedUncertainOp) {
			t.Fatalf("blind publish retry err = %v, want ErrPublishReconciliationRequired wrapping state.ErrUnresolvedUncertainOp", retryErr)
		}
		if pusher.PushCount() != 1 || httpHits.Load() != 1 {
			t.Fatalf("blind retry caused duplicate side effects: push=%d http=%d", pusher.PushCount(), httpHits.Load())
		}

		// Reconciler MUST classify as ActionEscalateHuman and VerifyBeforeResume MUST refuse blind resume.
		cpStore, err := recovery.NewCheckpointStore(fx.RootDir, recovery.WithCheckpointClock(clk.Now))
		if err != nil {
			t.Fatalf("NewCheckpointStore: %v", err)
		}
		rec, err := recovery.NewReconciler(fx.Store, cpStore, NewRecordingSandbox(nil, nil), nil, clk.Now)
		if err != nil {
			t.Fatalf("NewReconciler: %v", err)
		}

		outcome, err := rec.ReconcileTask(context.Background(), fx.ProjectID, fx.TaskID, 30*time.Second)
		if err != nil {
			t.Fatalf("ReconcileTask: %v", err)
		}
		if outcome.Action != recovery.ActionEscalateHuman {
			t.Fatalf("ReconcileTask action = %q, want %q (%s)", outcome.Action, recovery.ActionEscalateHuman, outcome.Reason)
		}
		if len(outcome.UnresolvedUncertainOps) != 1 || outcome.UnresolvedUncertainOps[0] != "publish-pr-1" {
			t.Fatalf("UnresolvedUncertainOps = %v, want [publish-pr-1]", outcome.UnresolvedUncertainOps)
		}

		if _, _, vErr := rec.VerifyBeforeResume(context.Background(), fx.ProjectID, fx.TaskID, "worker-auto-retry", 30*time.Second); !errors.Is(vErr, recovery.ErrHumanEscalationRequired) {
			t.Fatalf("VerifyBeforeResume err = %v, want recovery.ErrHumanEscalationRequired", vErr)
		}
		if active, err := fx.Store.IsLeaseActive(fx.ProjectID, fx.TaskID); err != nil || active {
			t.Fatalf("no lease may be acquired while unresolved publish op exists: active=%v err=%v", active, err)
		}

		// After human confirms PR #88 was created on GitHub, reconciliation clears the escalation.
		if _, err := fx.Store.ResolveUncertainOp(
			fx.ProjectID, fx.TaskID, fx.AttemptID, "publish-pr-1",
			state.OutcomeConfirmedApplied, "human confirmed PR #88 exists on GitHub", "human-reviewer",
		); err != nil {
			t.Fatalf("ResolveUncertainOp: %v", err)
		}
		afterOutcome, err := rec.ReconcileTask(context.Background(), fx.ProjectID, fx.TaskID, 30*time.Second)
		if err != nil {
			t.Fatalf("ReconcileTask(after human resolve): %v", err)
		}
		if afterOutcome.Action != recovery.ActionNoop || len(afterOutcome.UnresolvedUncertainOps) != 0 {
			t.Fatalf("expected ActionNoop with 0 unresolved ops after resolution, got %+v", afterOutcome)
		}
	})

	t.Run("R12_UncertainGitHubPR502And504AfterSideEffect", func(t *testing.T) {
		const rawBodyCanary = "UPSTREAM_DIAGNOSTIC_SENSITIVE_MARKER_50X"

		cases := []struct {
			name       string
			statusCode int
			completed  bool
		}{
			{name: "http_502_completed_task", statusCode: http.StatusBadGateway, completed: true},
			{name: "http_504_completed_task", statusCode: http.StatusGatewayTimeout, completed: true},
			{name: "http_502_running_task", statusCode: http.StatusBadGateway, completed: false},
			{name: "http_504_running_task", statusCode: http.StatusGatewayTimeout, completed: false},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clk := NewManualClock(time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC))
				fx := SeedPublishApprovedTask(t, clk, "proj-r12", state.TaskID("task-"+tc.name), tc.completed)

				var httpHits atomic.Int32
				srv := NewOfflineHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					httpHits.Add(1)
					// Server simulates side effect before proxy returns ambiguous 502/504.
					w.WriteHeader(tc.statusCode)
					_, _ = w.Write([]byte("proxy error " + rawBodyCanary + " " + TestGitHubToken))
				}))

				ghClient, err := publisher.NewHTTPGitHubClient(publisher.GitHubConfig{
					BaseURL:    srv.URL,
					Token:      TestGitHubToken,
					HTTPClient: srv.Client(),
				})
				if err != nil {
					t.Fatalf("NewHTTPGitHubClient: %v", err)
				}

				pusher := NewRecordingGitPusher()
				pub, err := publisher.NewPublisher(fx.Store, pusher, ghClient, publisher.WithClock(clk.Now))
				if err != nil {
					t.Fatalf("NewPublisher: %v", err)
				}

				pubReq := publisher.PublishRequest{
					ProjectID:   fx.ProjectID,
					TaskID:      fx.TaskID,
					AttemptID:   fx.AttemptID,
					TargetRepo:  "g-latam/fragua",
					HeadBranch:  "fix/" + tc.name,
					BaseBranch:  "main",
					Title:       "fix: handle ambiguous proxy failure",
					Body:        "Redacted PR body.",
					DiffSHA:     fx.DiffSHA,
					HeadSHA:     fx.HeadSHA,
					DiffPackage: &fx.DiffPkg,
				}

				_, pubErr := pub.PublishAuthorizedPR(context.Background(), pubReq)
				if !errors.Is(pubErr, publisher.ErrGitHubUnavailable) {
					t.Fatalf("HTTP %d err = %v, want publisher.ErrGitHubUnavailable", tc.statusCode, pubErr)
				}
				if strings.Contains(pubErr.Error(), TestGitHubToken) || strings.Contains(pubErr.Error(), rawBodyCanary) {
					t.Fatalf("HTTP %d error leaked token or raw body: %q", tc.statusCode, pubErr.Error())
				}
				if pusher.PushCount() != 1 || httpHits.Load() != 1 {
					t.Fatalf("expected 1 push and 1 HTTP hit, got push=%d http=%d", pusher.PushCount(), httpHits.Load())
				}

				// Uncertain op persisted as OutcomeUnknown.
				task, err := fx.Store.GetTask(fx.ProjectID, fx.TaskID)
				if err != nil {
					t.Fatalf("GetTask: %v", err)
				}
				if !task.Attempts[0].HasUnresolvedUncertainOps() || task.Attempts[0].UncertainOps[0].Outcome != state.OutcomeUnknown {
					t.Fatalf("expected OutcomeUnknown persisted, got %+v", task.Attempts[0].UncertainOps)
				}

				// Blind retry MUST be rejected without duplicate push or HTTP call.
				_, retryErr := pub.PublishAuthorizedPR(context.Background(), pubReq)
				if !errors.Is(retryErr, publisher.ErrPublishReconciliationRequired) || !errors.Is(retryErr, state.ErrUnresolvedUncertainOp) {
					t.Fatalf("blind retry err = %v, want ErrPublishReconciliationRequired wrapping ErrUnresolvedUncertainOp", retryErr)
				}
				if pusher.PushCount() != 1 || httpHits.Load() != 1 {
					t.Fatalf("blind retry duplicated side effects: push=%d http=%d", pusher.PushCount(), httpHits.Load())
				}

				// Reconciler MUST classify as ActionEscalateHuman and VerifyBeforeResume MUST fail closed.
				cpStore, err := recovery.NewCheckpointStore(fx.RootDir, recovery.WithCheckpointClock(clk.Now))
				if err != nil {
					t.Fatalf("NewCheckpointStore: %v", err)
				}
				rec, err := recovery.NewReconciler(fx.Store, cpStore, NewRecordingSandbox(nil, nil), nil, clk.Now)
				if err != nil {
					t.Fatalf("NewReconciler: %v", err)
				}

				outcome, err := rec.ReconcileTask(context.Background(), fx.ProjectID, fx.TaskID, 30*time.Second)
				if err != nil {
					t.Fatalf("ReconcileTask: %v", err)
				}
				if outcome.Action != recovery.ActionEscalateHuman {
					t.Fatalf("ReconcileTask action = %q, want %q (%s)", outcome.Action, recovery.ActionEscalateHuman, outcome.Reason)
				}
				if len(outcome.UnresolvedUncertainOps) != 1 || outcome.UnresolvedUncertainOps[0] != "publish-pr-1" {
					t.Fatalf("UnresolvedUncertainOps = %v, want [publish-pr-1]", outcome.UnresolvedUncertainOps)
				}

				if _, _, vErr := rec.VerifyBeforeResume(context.Background(), fx.ProjectID, fx.TaskID, "worker-blind-retry", 30*time.Second); !errors.Is(vErr, recovery.ErrHumanEscalationRequired) {
					t.Fatalf("VerifyBeforeResume err = %v, want recovery.ErrHumanEscalationRequired", vErr)
				}

				// For running/interrupted tasks, once a human confirms the PR was NOT created,
				// VerifyBeforeResume unlocks safely and issues a fresh lease.
				if !tc.completed {
					if _, err := fx.Store.ResolveUncertainOp(
						fx.ProjectID, fx.TaskID, fx.AttemptID, "publish-pr-1",
						state.OutcomeConfirmedNotApplied, "human confirmed no remote PR created", "human-reviewer",
					); err != nil {
						t.Fatalf("ResolveUncertainOp: %v", err)
					}
					lease, resumed, err := rec.VerifyBeforeResume(context.Background(), fx.ProjectID, fx.TaskID, "worker-human-cleared", 30*time.Second)
					if err != nil {
						t.Fatalf("VerifyBeforeResume after human resolution err = %v", err)
					}
					if resumed.Action != recovery.ActionSafeResume || lease.Owner != "worker-human-cleared" {
						t.Fatalf("unexpected post-resolution resume: outcome=%+v lease=%+v", resumed, lease)
					}
				}
			})
		}
	})
}
