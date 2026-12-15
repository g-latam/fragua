package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recordedCall struct {
	req CommandRequest
}

type fakeExecutor struct {
	mu      sync.Mutex
	calls   []recordedCall
	handler func(ctx context.Context, req CommandRequest) (CommandResult, error)
}

func (f *fakeExecutor) Run(ctx context.Context, req CommandRequest) (CommandResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{req: req})
	h := f.handler
	f.mu.Unlock()

	if h != nil {
		return h(ctx, req)
	}
	return CommandResult{Stdout: "ok", ExitCode: 0}, nil
}

func (f *fakeExecutor) Calls() []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func newTestRunner(t *testing.T, exec CommandExecutor) *LimaRunner {
	t.Helper()
	manifestPath := filepath.Join("..", "..", "infra", "lima", "factory.yaml")
	factoryCtlPath := filepath.Join("..", "..", "infra", "lima", "factoryctl")
	limaHome := filepath.Join(t.TempDir(), "isolated-lima-home")

	runner, err := NewLimaRunner(LimaRunnerConfig{
		FactoryCtlPath: factoryCtlPath,
		ManifestPath:   manifestPath,
		InstanceName:   "fragua-test",
		LimaHome:       limaHome,
		Executor:       exec,
	})
	if err != nil {
		t.Fatalf("NewLimaRunner failed: %v", err)
	}
	return runner
}

func TestNewLimaRunner_RejectsUnsafeLimaHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join("..", "..", "infra", "lima", "factory.yaml")
	factoryCtlPath := filepath.Join("..", "..", "infra", "lima", "factoryctl")

	badHomes := []string{
		"",
		filepath.Join(home, ".lima"),
		home,
		filepath.Join(home, ".docker", "lima"),
		filepath.Join(home, "Library", "Containers", "UTM"),
	}

	for _, bad := range badHomes {
		_, err := NewLimaRunner(LimaRunnerConfig{
			FactoryCtlPath: factoryCtlPath,
			ManifestPath:   manifestPath,
			InstanceName:   "fragua-test",
			LimaHome:       bad,
			Executor:       &fakeExecutor{},
		})
		if err == nil {
			t.Fatalf("expected NewLimaRunner to reject unsafe LimaHome %q", bad)
		}
	}
}

func TestLimaRunner_FullLifecycleAndCredentialIsolation(t *testing.T) {
	exec := &fakeExecutor{
		handler: func(_ context.Context, req CommandRequest) (CommandResult, error) {
			if err := ValidateNoCredentials(req.Env); err != nil {
				t.Errorf("credential leaked into executor env: %v", err)
			}
			return CommandResult{Stdout: "tests passed\n", ExitCode: 0}, nil
		},
	}
	runner := newTestRunner(t, exec)

	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "app.ts"), []byte("export const ok = true;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	prepared, err := runner.PrepareTask(ctx, TaskPrepareRequest{
		TaskID:       "task-162",
		WorkspaceSrc: src,
	})
	if err != nil {
		t.Fatalf("PrepareTask failed: %v", err)
	}
	if prepared.TransferSummary.FilesCopied != 1 {
		t.Fatalf("expected 1 staged file, got %d", prepared.TransferSummary.FilesCopied)
	}
	if _, err := os.Stat(filepath.Join(prepared.StagingDir, "app.ts")); err != nil {
		t.Fatalf("expected staged file to exist: %v", err)
	}

	res, err := runner.Exec(ctx, ExecRequest{
		TaskID:  "task-162",
		Command: []string{"npm", "test"},
		Env: map[string]string{
			"CI":             "true",
			"OPENAI_API_KEY": "sk-proj-must-never-cross-boundary-123456",
			"GH_TOKEN":       "ghp_mustnevercrossboundary1234567890abcd",
		},
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("Exec failed: %v", err)
	}
	if res.ExitCode != 0 || res.Stdout != "tests passed\n" {
		t.Fatalf("unexpected Exec result: %+v", res)
	}

	if err := runner.Stop(ctx); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if err := runner.Cleanup(ctx, "task-162"); err != nil {
		t.Fatalf("Cleanup failed: %v", err)
	}

	// Auto-created staging directory must be removed after Cleanup.
	if _, err := os.Stat(prepared.StagingDir); !os.IsNotExist(err) {
		t.Fatalf("expected staging dir %q to be deleted on Cleanup", prepared.StagingDir)
	}

	calls := exec.Calls()
	if len(calls) != 5 {
		t.Fatalf("expected 5 executor calls (validate, reset, exec, stop, cleanup-reset), got %d", len(calls))
	}
	if calls[0].req.Args[0] != "validate" {
		t.Fatalf("expected call 0 to be validate, got %v", calls[0].req.Args)
	}
	if calls[1].req.Args[0] != "reset-ephemeral" {
		t.Fatalf("expected call 1 to be reset-ephemeral, got %v", calls[1].req.Args)
	}
	if calls[2].req.Args[0] != "exec-task" {
		t.Fatalf("expected call 2 to be exec-task, got %v", calls[2].req.Args)
	}
	joinedExecArgs := strings.Join(calls[2].req.Args, " ")
	if strings.Contains(joinedExecArgs, "OPENAI_API_KEY") || strings.Contains(joinedExecArgs, "GH_TOKEN") {
		t.Fatalf("secret env var leaked into exec-task args: %s", joinedExecArgs)
	}
	if !slices.Contains(calls[2].req.Args, "CI=true") {
		t.Fatalf("expected allowlisted CI=true in exec-task args, got: %v", calls[2].req.Args)
	}
	if calls[3].req.Args[0] != "stop" {
		t.Fatalf("expected call 3 to be stop, got %v", calls[3].req.Args)
	}
	if calls[4].req.Args[0] != "reset-ephemeral" {
		t.Fatalf("expected call 4 to be reset-ephemeral, got %v", calls[4].req.Args)
	}
}

func TestLimaRunner_EnforcesConcurrencyOne(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var firstCall atomic.Bool

	exec := &fakeExecutor{
		handler: func(_ context.Context, req CommandRequest) (CommandResult, error) {
			if req.Args[0] == "reset-ephemeral" && firstCall.CompareAndSwap(false, true) {
				close(started)
				<-release
			}
			return CommandResult{ExitCode: 0}, nil
		},
	}
	runner := newTestRunner(t, exec)

	var wg sync.WaitGroup
	wg.Add(1)
	var firstErr error
	go func() {
		defer wg.Done()
		_, firstErr = runner.PrepareTask(context.Background(), TaskPrepareRequest{TaskID: "task-1"})
	}()

	<-started

	// Second concurrent PrepareTask must fail immediately with ErrSandboxBusy.
	_, secondErr := runner.PrepareTask(context.Background(), TaskPrepareRequest{TaskID: "task-2"})
	if !errors.Is(secondErr, ErrSandboxBusy) {
		t.Fatalf("expected ErrSandboxBusy for concurrent PrepareTask, got: %v", secondErr)
	}

	close(release)
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("expected first PrepareTask to succeed, got: %v", firstErr)
	}

	// Even after PrepareTask finishes, a second task cannot start until Cleanup runs.
	_, thirdErr := runner.PrepareTask(context.Background(), TaskPrepareRequest{TaskID: "task-3"})
	if !errors.Is(thirdErr, ErrSandboxBusy) {
		t.Fatalf("expected ErrSandboxBusy while task-1 is active, got: %v", thirdErr)
	}

	if err := runner.Cleanup(context.Background(), "task-1"); err != nil {
		t.Fatalf("Cleanup failed: %v", err)
	}

	// After Cleanup, a new task can be prepared.
	if _, err := runner.PrepareTask(context.Background(), TaskPrepareRequest{TaskID: "task-3"}); err != nil {
		t.Fatalf("expected task-3 to succeed after cleanup, got: %v", err)
	}
}

func TestLimaRunner_TimeoutHandling(t *testing.T) {
	exec := &fakeExecutor{
		handler: func(ctx context.Context, req CommandRequest) (CommandResult, error) {
			if req.Args[0] == "exec-task" {
				<-ctx.Done()
				return CommandResult{ExitCode: 124}, ctx.Err()
			}
			return CommandResult{ExitCode: 0}, nil
		},
	}
	runner := newTestRunner(t, exec)

	if _, err := runner.PrepareTask(context.Background(), TaskPrepareRequest{TaskID: "task-timeout"}); err != nil {
		t.Fatalf("PrepareTask failed: %v", err)
	}

	_, err := runner.Exec(context.Background(), ExecRequest{
		TaskID:  "task-timeout",
		Command: []string{"sleep", "999"},
		Timeout: 30 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got: %v", err)
	}
}

func TestLimaRunner_CleanupOnPrepareErrorReleasesLockAndStagingDir(t *testing.T) {
	failReset := true
	exec := &fakeExecutor{
		handler: func(_ context.Context, req CommandRequest) (CommandResult, error) {
			if req.Args[0] == "reset-ephemeral" && failReset {
				return CommandResult{ExitCode: 1, Stderr: "vm reset error"}, errors.New("reset failed")
			}
			return CommandResult{ExitCode: 0}, nil
		},
	}
	runner := newTestRunner(t, exec)

	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "file.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	prepared, err := runner.PrepareTask(context.Background(), TaskPrepareRequest{
		TaskID:       "task-fail",
		WorkspaceSrc: src,
	})
	if err == nil {
		t.Fatal("expected PrepareTask to fail when reset-ephemeral fails")
	}
	if prepared.StagingDir != "" {
		if _, statErr := os.Stat(prepared.StagingDir); !os.IsNotExist(statErr) {
			t.Fatalf("expected staging dir to be cleaned up on error")
		}
	}

	// Lock must be released so a subsequent PrepareTask succeeds cleanly.
	failReset = false
	if _, err := runner.PrepareTask(context.Background(), TaskPrepareRequest{TaskID: "task-recover"}); err != nil {
		t.Fatalf("expected runner to recover after failed prepare, got: %v", err)
	}
}

func TestLimaRunner_RejectsInvalidManifestOnPrepare(t *testing.T) {
	badManifest := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(badManifest, []byte("vmType: qemu\narch: x86_64\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	exec := &fakeExecutor{}
	runner, err := NewLimaRunner(LimaRunnerConfig{
		FactoryCtlPath: filepath.Join("..", "..", "infra", "lima", "factoryctl"),
		ManifestPath:   badManifest,
		InstanceName:   "fragua-bad",
		LimaHome:       filepath.Join(t.TempDir(), "lima"),
		Executor:       exec,
	})
	if err != nil {
		t.Fatalf("NewLimaRunner failed: %v", err)
	}

	_, err = runner.PrepareTask(context.Background(), TaskPrepareRequest{TaskID: "task-bad"})
	if err == nil {
		t.Fatal("expected PrepareTask to reject invalid manifest")
	}
	if len(exec.Calls()) != 0 {
		t.Fatalf("executor must not be invoked when static manifest validation fails, got %d calls", len(exec.Calls()))
	}
}

func TestLimaRunner_RejectsExecWithoutPrepareOrUnsafeWorkdir(t *testing.T) {
	runner := newTestRunner(t, &fakeExecutor{})

	if _, err := runner.Exec(context.Background(), ExecRequest{
		TaskID:  "unprepared",
		Command: []string{"echo", "hi"},
	}); !errors.Is(err, ErrTaskNotPrepared) {
		t.Fatalf("expected ErrTaskNotPrepared, got: %v", err)
	}

	if _, err := runner.PrepareTask(context.Background(), TaskPrepareRequest{TaskID: "t1"}); err != nil {
		t.Fatal(err)
	}

	if _, err := runner.Exec(context.Background(), ExecRequest{
		TaskID:  "t1",
		Workdir: "/etc",
		Command: []string{"ls"},
	}); err == nil {
		t.Fatal("expected error for workdir outside /work")
	}

	if _, err := runner.Exec(context.Background(), ExecRequest{
		TaskID:  "t1",
		Command: []string{"echo", "hi"},
		Env:     map[string]string{"CI": "sk-proj-1234567890abcdef1234567890"},
	}); !errors.Is(err, ErrCredentialLeak) {
		t.Fatalf("expected ErrCredentialLeak for smuggled secret, got: %v", err)
	}
}

func TestLimaRunner_BlocksConcurrentExecAndCleanupDuringExec(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	exec := &fakeExecutor{
		handler: func(_ context.Context, req CommandRequest) (CommandResult, error) {
			if req.Args[0] == "exec-task" {
				close(started)
				<-release
			}
			return CommandResult{ExitCode: 0}, nil
		},
	}
	runner := newTestRunner(t, exec)

	if _, err := runner.PrepareTask(context.Background(), TaskPrepareRequest{TaskID: "task-exec"}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	var firstErr error
	go func() {
		defer wg.Done()
		_, firstErr = runner.Exec(context.Background(), ExecRequest{
			TaskID:  "task-exec",
			Workdir: "/work/sub",
			Command: []string{"go", "test", "./..."},
		})
	}()

	<-started

	if _, err := runner.Exec(context.Background(), ExecRequest{
		TaskID:  "task-exec",
		Command: []string{"echo", "second"},
	}); !errors.Is(err, ErrSandboxBusy) {
		t.Fatalf("expected ErrSandboxBusy for overlapping Exec, got: %v", err)
	}

	if err := runner.Cleanup(context.Background(), "task-exec"); !errors.Is(err, ErrSandboxBusy) {
		t.Fatalf("expected ErrSandboxBusy for Cleanup during Exec, got: %v", err)
	}

	close(release)
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("expected first Exec to succeed, got: %v", firstErr)
	}
	if err := runner.Cleanup(context.Background(), "task-exec"); err != nil {
		t.Fatalf("expected Cleanup to succeed after Exec finishes, got: %v", err)
	}
}
