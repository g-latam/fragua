package worker

import (
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/sandbox"
)

type mockSandboxRunner struct {
	mu           sync.Mutex
	prepareCalls []sandbox.TaskPrepareRequest
	execCalls    []sandbox.ExecRequest
	stopCalls    int
	cleanupCalls []string

	prepareFn func(ctx context.Context, req sandbox.TaskPrepareRequest) (sandbox.PreparedTask, error)
	execFn    func(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error)
	cleanupFn func(ctx context.Context, taskID string) error
}

func (m *mockSandboxRunner) PrepareTask(ctx context.Context, req sandbox.TaskPrepareRequest) (sandbox.PreparedTask, error) {
	m.mu.Lock()
	m.prepareCalls = append(m.prepareCalls, req)
	fn := m.prepareFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return sandbox.PreparedTask{TaskID: req.TaskID}, nil
}

func (m *mockSandboxRunner) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	m.mu.Lock()
	reqCopy := req
	reqCopy.Command = slices.Clone(req.Command)
	m.execCalls = append(m.execCalls, reqCopy)
	fn := m.execFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return sandbox.ExecResult{Stdout: "ok\n", ExitCode: 0}, nil
}

func (m *mockSandboxRunner) Stop(ctx context.Context) error {
	m.mu.Lock()
	m.stopCalls++
	m.mu.Unlock()
	return nil
}

func (m *mockSandboxRunner) Cleanup(ctx context.Context, taskID string) error {
	m.mu.Lock()
	m.cleanupCalls = append(m.cleanupCalls, taskID)
	fn := m.cleanupFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, taskID)
	}
	return nil
}

func (m *mockSandboxRunner) ExecCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.execCalls)
}

func (m *mockSandboxRunner) PrepareCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.prepareCalls)
}

func (m *mockSandboxRunner) CleanupCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.cleanupCalls)
}

func mustWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestToolDefinitionsAndSideEffectClassification(t *testing.T) {
	ws := t.TempDir()
	runner := &mockSandboxRunner{}

	exec, err := NewToolExecutor(ToolConfig{
		WorkspaceRoot: ws,
		Sandbox:       runner,
	})
	if err != nil {
		t.Fatalf("NewToolExecutor failed: %v", err)
	}

	defs := exec.Definitions()
	if len(defs) != 4 {
		t.Fatalf("Definitions() count = %d, want 4", len(defs))
	}

	req := model.Request{
		Model:    "test-model",
		Messages: []model.Message{{Role: model.RoleUser, Content: "hello"}},
		Tools:    defs,
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("Request.Validate() with executor definitions failed: %v", err)
	}

	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Name)
	}
	for _, want := range []string{ToolListFiles, ToolReadFile, ToolWriteFile, ToolRunCommand} {
		if !slices.Contains(names, want) {
			t.Errorf("missing tool definition %q in %v", want, names)
		}
	}

	if exec.IsSideEffecting(ToolListFiles) {
		t.Errorf("list_files must not be side-effecting")
	}
	if exec.IsSideEffecting(ToolReadFile) {
		t.Errorf("read_file must not be side-effecting")
	}
	if !exec.IsSideEffecting(ToolWriteFile) {
		t.Errorf("write_file must be side-effecting")
	}
	if !exec.IsSideEffecting(ToolRunCommand) {
		t.Errorf("run_command must be side-effecting")
	}
}

func TestToolListFilesOmitsSecretsAndSymlinks(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	mustWriteFile(t, filepath.Join(ws, "main.go"), []byte("package main\n"))
	mustWriteFile(t, filepath.Join(ws, "pkg/util.go"), []byte("package pkg\n"))
	mustWriteFile(t, filepath.Join(ws, ".env"), []byte("SECRET_TOKEN=supersecretvalue123"))
	mustWriteFile(t, filepath.Join(ws, ".env.local"), []byte("API_KEY=abcdef1234567890"))
	mustWriteFile(t, filepath.Join(ws, "cert.pem"), []byte("-----BEGIN PRIVATE KEY-----"))
	mustWriteFile(t, filepath.Join(ws, "server.key"), []byte("keydata"))
	mustWriteFile(t, filepath.Join(ws, ".ssh/id_rsa"), []byte("ssh-key"))
	mustWriteFile(t, filepath.Join(ws, ".aws/credentials"), []byte("aws"))
	mustWriteFile(t, filepath.Join(outside, "escape.txt"), []byte("outside"))

	if err := os.Symlink(filepath.Join(outside, "escape.txt"), filepath.Join(ws, "escape_link.txt")); err != nil {
		t.Fatalf("symlink failed: %v", err)
	}

	exec, err := NewToolExecutor(ToolConfig{
		WorkspaceRoot: ws,
		Sandbox:       &mockSandboxRunner{},
	})
	if err != nil {
		t.Fatalf("NewToolExecutor failed: %v", err)
	}

	res, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
		ID:        "tc-1",
		Name:      ToolListFiles,
		Arguments: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("list_files failed: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected OK=true, got error=%q", res.Error)
	}

	var payload struct {
		Files []string `json:"files"`
	}
	if err := json.Unmarshal([]byte(res.JSON()), &payload); err != nil {
		t.Fatalf("unmarshal tool result: %v", err)
	}
	want := []string{"main.go", "pkg/util.go"}
	if !slices.Equal(payload.Files, want) {
		t.Fatalf("listed files = %v, want %v", payload.Files, want)
	}

	// Reject traversal or forbidden path target in list_files.
	for _, badPath := range []string{"../", "/etc", ".ssh", ".aws", "escape_link.txt"} {
		_, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
			ID:        "tc-bad",
			Name:      ToolListFiles,
			Arguments: json.RawMessage(`{"path":` + jsonString(badPath) + `}`),
		})
		if !errors.Is(err, ErrToolDisallowed) {
			t.Errorf("list_files(%q) err = %v, want ErrToolDisallowed", badPath, err)
		}
	}
}

func TestToolReadFileSafetyTruncationAndRedaction(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	mustWriteFile(t, filepath.Join(ws, "hello.txt"), []byte("hello fragua"))
	mustWriteFile(t, filepath.Join(ws, "long.txt"), []byte(strings.Repeat("a", 200)))
	mustWriteFile(t, filepath.Join(ws, "leaky.txt"), []byte("token=ghp_1234567890abcdef1234567890abcd\nline2"))
	mustWriteFile(t, filepath.Join(ws, "binary.bin"), []byte{0xff, 0xfe, 0x00, 0x01})
	mustWriteFile(t, filepath.Join(ws, ".env"), []byte("DB_PASSWORD=topsecret"))
	mustWriteFile(t, filepath.Join(ws, "tls.key"), []byte("secret"))
	mustWriteFile(t, filepath.Join(ws, "cert.pem"), []byte("secret"))
	mustWriteFile(t, filepath.Join(outside, "secret.txt"), []byte("outside"))

	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(ws, "link.txt")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "linked_dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	exec, err := NewToolExecutor(ToolConfig{
		WorkspaceRoot:      ws,
		Sandbox:            &mockSandboxRunner{},
		MaxReadBytes:       128,
		MaxToolOutputBytes: 64,
		RedactSecrets:      true,
	})
	if err != nil {
		t.Fatalf("NewToolExecutor failed: %v", err)
	}

	// Normal read.
	res, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
		ID:        "tc-read-ok",
		Name:      ToolReadFile,
		Arguments: json.RawMessage(`{"path":"hello.txt"}`),
	})
	if err != nil || !res.OK {
		t.Fatalf("read_file(hello.txt) = (%+v, %v), want OK", res, err)
	}
	if !strings.Contains(res.JSON(), "hello fragua") {
		t.Errorf("expected content in JSON result, got %s", res.JSON())
	}

	// Redaction of secret content in regular file.
	resLeak, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
		ID:        "tc-read-leak",
		Name:      ToolReadFile,
		Arguments: json.RawMessage(`{"path":"leaky.txt"}`),
	})
	if err != nil || !resLeak.OK {
		t.Fatalf("read_file(leaky.txt) = (%+v, %v), want OK redacted", resLeak, err)
	}
	if !resLeak.Redacted {
		t.Errorf("expected Redacted=true for leaky.txt")
	}
	if strings.Contains(resLeak.JSON(), "ghp_1234567890abcdef1234567890abcd") {
		t.Errorf("raw secret leaked in tool result: %s", resLeak.JSON())
	}
	if !strings.Contains(resLeak.JSON(), "[REDACTED]") {
		t.Errorf("expected [REDACTED] placeholder in tool result: %s", resLeak.JSON())
	}

	// Truncation via max_bytes / MaxToolOutputBytes.
	mustWriteFile(t, filepath.Join(ws, "medium.txt"), []byte(strings.Repeat("b", 100)))
	resTrunc, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
		ID:        "tc-read-trunc",
		Name:      ToolReadFile,
		Arguments: json.RawMessage(`{"path":"medium.txt","max_bytes":20}`),
	})
	if err != nil || !resTrunc.OK {
		t.Fatalf("read_file(medium.txt) = (%+v, %v), want OK truncated", resTrunc, err)
	}
	if !resTrunc.Truncated {
		t.Errorf("expected Truncated=true")
	}

	// Missing regular file returns structured non-OK result without fatal disallowed error.
	resMissing, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
		ID:        "tc-read-missing",
		Name:      ToolReadFile,
		Arguments: json.RawMessage(`{"path":"does_not_exist.go"}`),
	})
	if err != nil {
		t.Fatalf("missing file returned unexpected error: %v", err)
	}
	if resMissing.OK {
		t.Fatalf("expected OK=false for missing file")
	}

	// Reject traversal, absolute paths, symlinks, secret filenames, binary, and oversized reads.
	rejectedPaths := []string{
		"../outside.txt",
		"/etc/passwd",
		"link.txt",
		"linked_dir/secret.txt",
		".env",
		"tls.key",
		"cert.pem",
		"binary.bin",
		"long.txt",
	}
	for _, p := range rejectedPaths {
		_, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
			ID:        "tc-reject",
			Name:      ToolReadFile,
			Arguments: json.RawMessage(`{"path":` + jsonString(p) + `}`),
		})
		if !errors.Is(err, ErrToolDisallowed) {
			t.Errorf("read_file(%q) err = %v, want ErrToolDisallowed", p, err)
		}
	}
}

func TestToolWriteFileAtomicAndSafe(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	if err := os.Symlink(filepath.Join(outside, "target.txt"), filepath.Join(ws, "link_out.txt")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "link_dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	exec, err := NewToolExecutor(ToolConfig{
		WorkspaceRoot: ws,
		Sandbox:       &mockSandboxRunner{},
		MaxWriteBytes: 64,
	})
	if err != nil {
		t.Fatalf("NewToolExecutor failed: %v", err)
	}

	// Valid nested write.
	res, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
		ID:        "tc-write-ok",
		Name:      ToolWriteFile,
		Arguments: json.RawMessage(`{"path":"src/hello.go","content":"package src\n"}`),
	})
	if err != nil || !res.OK {
		t.Fatalf("write_file valid failed: (%+v, %v)", res, err)
	}
	got, err := os.ReadFile(filepath.Join(ws, "src/hello.go"))
	if err != nil {
		t.Fatalf("read written file: %v", err)
	}
	if string(got) != "package src\n" {
		t.Fatalf("written content = %q, want %q", string(got), "package src\n")
	}

	// Reject disallowed paths & oversized writes.
	badCases := []struct {
		name    string
		path    string
		content string
	}{
		{name: "traversal", path: "../evil.txt", content: "nope"},
		{name: "absolute", path: filepath.Join(outside, "evil.txt"), content: "nope"},
		{name: "symlink target", path: "link_out.txt", content: "nope"},
		{name: "symlink parent dir", path: "link_dir/evil.txt", content: "nope"},
		{name: "dotenv", path: ".env", content: "SECRET=1"},
		{name: "dotenv variant", path: ".env.production", content: "SECRET=1"},
		{name: "pem key", path: "keys/app.pem", content: "pem"},
		{name: "key file", path: "app.key", content: "key"},
		{name: "ssh dir", path: ".ssh/authorized_keys", content: "ssh"},
		{name: "oversized", path: "big.txt", content: strings.Repeat("x", 100)},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			args := `{"path":` + jsonString(tc.path) + `,"content":` + jsonString(tc.content) + `}`
			_, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
				ID:        "tc-write-bad",
				Name:      ToolWriteFile,
				Arguments: json.RawMessage(args),
			})
			if !errors.Is(err, ErrToolDisallowed) {
				t.Errorf("write_file(%s) err = %v, want ErrToolDisallowed", tc.name, err)
			}
		})
	}

	// Ensure outside dir remained untouched.
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatalf("readdir outside: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("outside directory was modified: %v", entries)
	}
}

func TestToolRunCommandAllowlistAndSandboxDelegation(t *testing.T) {
	ws := t.TempDir()
	runner := &mockSandboxRunner{
		execFn: func(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
			if len(req.Command) >= 2 && req.Command[0] == "go" && req.Command[1] == "test" {
				return sandbox.ExecResult{
					Stdout:   "PASS\n",
					Stderr:   "",
					ExitCode: 0,
					Duration: 15 * time.Millisecond,
				}, nil
			}
			return sandbox.ExecResult{
				Stdout:   "ran " + strings.Join(req.Command, " "),
				ExitCode: 0,
			}, nil
		},
	}

	exec, err := NewToolExecutor(ToolConfig{
		WorkspaceRoot: ws,
		Sandbox:       runner,
	})
	if err != nil {
		t.Fatalf("NewToolExecutor failed: %v", err)
	}

	// Allowed commands execute strictly through sandbox.Runner.Exec.
	allowedCases := []string{
		`{"command":"go","args":["test","./..."]}`,
		`{"command":"node","args":["--version"]}`,
		`{"command":"npm","args":["test"]}`,
		`{"command":"git","args":["status","--short"]}`,
		`{"command":"git","args":["diff","HEAD"]}`,
		`{"command":"git","args":["log","-n","5"]}`,
	}
	for i, args := range allowedCases {
		res, err := exec.Execute(context.Background(), "task-42", model.ToolCall{
			ID:        "tc-cmd-ok",
			Name:      ToolRunCommand,
			Arguments: json.RawMessage(args),
		})
		if err != nil || !res.OK {
			t.Fatalf("case[%d] %s failed: (%+v, %v)", i, args, res, err)
		}
	}
	if runner.ExecCount() != len(allowedCases) {
		t.Fatalf("sandbox.Exec count = %d, want %d", runner.ExecCount(), len(allowedCases))
	}

	// Disallowed commands, mutating git subcommands, shell metacharacters, workdir escapes.
	beforeExec := runner.ExecCount()
	disallowedCases := []struct {
		name string
		args string
	}{
		{name: "shell sh", args: `{"command":"sh","args":["-c","echo hi"]}`},
		{name: "shell bash", args: `{"command":"bash","args":["-c","ls"]}`},
		{name: "non-allowlisted curl", args: `{"command":"curl","args":["https://example.com"]}`},
		{name: "non-allowlisted rm", args: `{"command":"rm","args":["-rf","/"]}`},
		{name: "path binary", args: `{"command":"/usr/bin/go","args":["version"]}`},
		{name: "git push", args: `{"command":"git","args":["push","origin","main"]}`},
		{name: "git commit", args: `{"command":"git","args":["commit","-m","hi"]}`},
		{name: "git bare", args: `{"command":"git"}`},
		{name: "git config override", args: `{"command":"git","args":["status","-c","core.pager=sh"]}`},
		{name: "git dir override", args: `{"command":"git","args":["--git-dir=/tmp","status"]}`},
		{name: "metachar semicolon", args: `{"command":"go","args":["version;rm"]}`},
		{name: "metachar pipe", args: `{"command":"go","args":["version|cat"]}`},
		{name: "metachar subshell", args: `{"command":"go","args":["$(whoami)"]}`},
		{name: "metachar backtick", args: `{"command":"go","args":["` + "`id`" + `"]}`},
		{name: "metachar redirect", args: `{"command":"go","args":["version>out"]}`},
		{name: "metachar newline", args: `{"command":"go","args":["version\nid"]}`},
		{name: "workdir escape", args: `{"command":"go","args":["version"],"workdir":"/etc"}`},
		{name: "workdir traversal", args: `{"command":"go","args":["version"],"workdir":"/work/../etc"}`},
	}
	for _, tc := range disallowedCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := exec.Execute(context.Background(), "task-42", model.ToolCall{
				ID:        "tc-cmd-bad",
				Name:      ToolRunCommand,
				Arguments: json.RawMessage(tc.args),
			})
			if !errors.Is(err, ErrToolDisallowed) {
				t.Errorf("run_command(%s) err = %v, want ErrToolDisallowed", tc.name, err)
			}
		})
	}
	if runner.ExecCount() != beforeExec {
		t.Fatalf("disallowed commands invoked sandbox.Exec: before=%d after=%d", beforeExec, runner.ExecCount())
	}
}

func TestToolRunCommandNonZeroExitAndInterruption(t *testing.T) {
	ws := t.TempDir()

	// Non-zero exit returns structured OK=false result so model can inspect test failures.
	runnerFail := &mockSandboxRunner{
		execFn: func(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
			return sandbox.ExecResult{
				Stdout:   "--- FAIL: TestX\n",
				Stderr:   "exit status 1\n",
				ExitCode: 1,
			}, errors.New("exit status 1")
		},
	}
	exec, err := NewToolExecutor(ToolConfig{WorkspaceRoot: ws, Sandbox: runnerFail})
	if err != nil {
		t.Fatalf("NewToolExecutor failed: %v", err)
	}

	res, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
		ID:        "tc-fail-exit",
		Name:      ToolRunCommand,
		Arguments: json.RawMessage(`{"command":"go","args":["test","./..."]}`),
	})
	if err != nil {
		t.Fatalf("non-zero command exit should not return fatal error, got: %v", err)
	}
	if res.OK {
		t.Fatalf("expected OK=false on non-zero exit code")
	}
	if res.ExitCode != 1 {
		t.Errorf("ExitCode = %d, want 1", res.ExitCode)
	}

	// Context cancellation propagates as error so worker can record ExecutionInterrupted.
	ctx, cancel := context.WithCancel(context.Background())
	runnerCancel := &mockSandboxRunner{
		execFn: func(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
			cancel()
			return sandbox.ExecResult{ExitCode: -1}, context.Canceled
		},
	}
	execCancel, err := NewToolExecutor(ToolConfig{WorkspaceRoot: ws, Sandbox: runnerCancel})
	if err != nil {
		t.Fatalf("NewToolExecutor failed: %v", err)
	}
	_, err = execCancel.Execute(ctx, "task-1", model.ToolCall{
		ID:        "tc-cancel",
		Name:      ToolRunCommand,
		Arguments: json.RawMessage(`{"command":"go","args":["test","./..."]}`),
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestToolDispatcherRejectsSchemaViolations(t *testing.T) {
	ws := t.TempDir()
	exec, err := NewToolExecutor(ToolConfig{
		WorkspaceRoot: ws,
		Sandbox:       &mockSandboxRunner{},
	})
	if err != nil {
		t.Fatalf("NewToolExecutor failed: %v", err)
	}

	badCalls := []model.ToolCall{
		{ID: "", Name: ToolListFiles, Arguments: json.RawMessage(`{}`)},
		{ID: "1", Name: "exec_shell", Arguments: json.RawMessage(`{}`)},
		{ID: "2", Name: ToolReadFile, Arguments: json.RawMessage(`{}`)},
		{ID: "3", Name: ToolReadFile, Arguments: json.RawMessage(`{"path":"a.go","extra":true}`)},
		{ID: "4", Name: ToolWriteFile, Arguments: json.RawMessage(`{"path":"a.go","content":123}`)},
		{ID: "5", Name: ToolRunCommand, Arguments: json.RawMessage(`not-json`)},
	}
	for _, tc := range badCalls {
		_, err := exec.Execute(context.Background(), "task-1", tc)
		if !errors.Is(err, ErrToolDisallowed) {
			t.Errorf("call %+v err = %v, want ErrToolDisallowed", tc, err)
		}
	}
}

func TestToolRunCommandConfigurableAllowlistTruncationAndRedaction(t *testing.T) {
	ws := t.TempDir()
	runner := &mockSandboxRunner{
		execFn: func(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
			return sandbox.ExecResult{
				Stdout:   "Bearer sk-proj-1234567890abcdef1234567890 " + strings.Repeat("z", 120),
				Stderr:   strings.Repeat("e", 120),
				ExitCode: 0,
			}, nil
		},
	}

	exec, err := NewToolExecutor(ToolConfig{
		WorkspaceRoot:      ws,
		Sandbox:            runner,
		MaxToolOutputBytes: 48,
		RedactSecrets:      true,
		AllowedCommands: map[string]CommandRule{
			"pytest": {AllowedSubcommands: []string{"-q"}},
		},
	})
	if err != nil {
		t.Fatalf("NewToolExecutor failed: %v", err)
	}

	// Default "go" is no longer allowed under custom allowlist.
	if _, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
		ID:        "tc-custom-deny",
		Name:      ToolRunCommand,
		Arguments: json.RawMessage(`{"command":"go","args":["version"]}`),
	}); !errors.Is(err, ErrToolDisallowed) {
		t.Fatalf("expected ErrToolDisallowed for go under custom allowlist, got %v", err)
	}

	// Configured "pytest -q" executes, redacts secret, and truncates output.
	res, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
		ID:        "tc-custom-ok",
		Name:      ToolRunCommand,
		Arguments: json.RawMessage(`{"command":"pytest","args":["-q"]}`),
	})
	if err != nil || !res.OK {
		t.Fatalf("pytest -q failed: (%+v, %v)", res, err)
	}
	if !res.Redacted {
		t.Errorf("expected Redacted=true")
	}
	if !res.Truncated {
		t.Errorf("expected Truncated=true")
	}
	if strings.Contains(res.JSON(), "sk-proj-1234567890abcdef1234567890") {
		t.Errorf("secret leaked in command stdout: %s", res.JSON())
	}
	if len(res.Stdout)+len(res.Stderr) > 48 {
		t.Errorf("combined output %d exceeds MaxToolOutputBytes 48", len(res.Stdout)+len(res.Stderr))
	}
}

func TestToolListFilesSubdirAndMaxEntries(t *testing.T) {
	ws := t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "sub/a.go"), []byte("package sub\n"))
	mustWriteFile(t, filepath.Join(ws, "sub/b.go"), []byte("package sub\n"))
	mustWriteFile(t, filepath.Join(ws, "sub/c.go"), []byte("package sub\n"))

	exec, err := NewToolExecutor(ToolConfig{
		WorkspaceRoot: ws,
		Sandbox:       &mockSandboxRunner{},
	})
	if err != nil {
		t.Fatalf("NewToolExecutor failed: %v", err)
	}

	res, err := exec.Execute(context.Background(), "task-1", model.ToolCall{
		ID:        "tc-sub",
		Name:      ToolListFiles,
		Arguments: json.RawMessage(`{"path":"sub","max_entries":2}`),
	})
	if err != nil || !res.OK {
		t.Fatalf("list_files(sub) failed: (%+v, %v)", res, err)
	}
	if !res.Truncated {
		t.Errorf("expected Truncated=true when max_entries=2 and 3 files exist")
	}
	if len(res.Files) != 2 {
		t.Errorf("got %d files, want 2: %v", len(res.Files), res.Files)
	}
}

func TestWorkerPackageNeverImportsOSExec(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range file.Imports {
			if strings.Trim(imp.Path.Value, `"`) == "os/exec" {
				t.Errorf("%s imports os/exec, which is forbidden outside internal/sandbox", name)
			}
		}
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
