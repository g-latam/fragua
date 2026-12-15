package publisher

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewOSGitPusherValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  OSGitPusherConfig
	}{
		{
			name: "empty repo dir",
			cfg:  OSGitPusherConfig{},
		},
		{
			name: "whitespace repo dir",
			cfg:  OSGitPusherConfig{RepoDir: "   "},
		},
		{
			name: "flag injection repo dir",
			cfg:  OSGitPusherConfig{RepoDir: "--exec-path=/tmp/evil"},
		},
		{
			name: "flag injection remote",
			cfg:  OSGitPusherConfig{RepoDir: "/tmp/repo", Remote: "--upload-pack=evil"},
		},
		{
			name: "short flag remote",
			cfg:  OSGitPusherConfig{RepoDir: "/tmp/repo", Remote: "-u"},
		},
		{
			name: "remote with whitespace",
			cfg:  OSGitPusherConfig{RepoDir: "/tmp/repo", Remote: "origin --force"},
		},
		{
			name: "remote with embedded URL credentials",
			cfg:  OSGitPusherConfig{RepoDir: "/tmp/repo", Remote: "https://user:ghp_secretToken1234567890123456@github.com/g-latam/fragua.git"},
		},
		{
			name: "git binary with flag prefix",
			cfg:  OSGitPusherConfig{RepoDir: "/tmp/repo", GitBinary: "-git"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewOSGitPusher(tc.cfg)
			if !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("NewOSGitPusher(%+v) error = %v, want ErrInvalidRequest", tc.cfg, err)
			}
			if p != nil {
				t.Fatalf("expected nil pusher on invalid config")
			}
			if strings.Contains(err.Error(), "ghp_secretToken") {
				t.Fatalf("error leaked secret token: %q", err.Error())
			}
		})
	}

	p, err := NewOSGitPusher(OSGitPusherConfig{RepoDir: "/tmp/valid-repo"})
	if err != nil {
		t.Fatalf("valid NewOSGitPusher() error: %v", err)
	}
	if p == nil {
		t.Fatal("expected non-nil pusher")
	}
}

func TestOSGitPusherPushBranchFakeRunnerHappyPath(t *testing.T) {
	const headSHA = "0123456789abcdef0123456789abcdef01234567"

	var (
		capturedName string
		capturedArgs []string
		calls        int
	)
	p, err := NewOSGitPusher(OSGitPusherConfig{
		RepoDir: "/tmp/workspace-repo",
		Remote:  "origin",
		Runner: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			calls++
			capturedName = name
			capturedArgs = append([]string(nil), args...)
			return []byte("To origin\n * [new branch] feat/sh0-10 -> feat/sh0-10\n"), nil
		},
	})
	if err != nil {
		t.Fatalf("NewOSGitPusher() error: %v", err)
	}

	// Ensure OSGitPusher satisfies publisher.GitPusher.
	var _ GitPusher = p

	if err := p.PushBranch(context.Background(), PushRequest{
		Owner:   "g-latam",
		Repo:    "fragua",
		Branch:  "feat/sh0-10-cli",
		HeadSHA: headSHA,
	}); err != nil {
		t.Fatalf("PushBranch() error: %v", err)
	}

	if calls != 1 {
		t.Fatalf("runner calls = %d, want 1", calls)
	}
	if capturedName != "git" {
		t.Errorf("binary = %q, want git", capturedName)
	}

	wantArgs := []string{
		"-C", "/tmp/workspace-repo",
		"push", "--no-verify",
		"origin",
		headSHA + ":refs/heads/feat/sh0-10-cli",
	}
	if len(capturedArgs) != len(wantArgs) {
		t.Fatalf("args = %#v, want %#v", capturedArgs, wantArgs)
	}
	for i := range wantArgs {
		if capturedArgs[i] != wantArgs[i] {
			t.Errorf("args[%d] = %q, want %q", i, capturedArgs[i], wantArgs[i])
		}
	}

	// Explicitly verify dangerous flags are never passed.
	for _, arg := range capturedArgs {
		switch arg {
		case "--force", "-f", "--force-with-lease", "--delete", "-d", "--mirror", "--prune":
			t.Fatalf("forbidden git flag %q found in args %#v", arg, capturedArgs)
		}
	}

	// Passing refs/heads/<branch> must normalize cleanly without duplicating refs/heads/.
	capturedArgs = nil
	if err := p.PushBranch(context.Background(), PushRequest{
		Owner:   "g-latam",
		Repo:    "fragua",
		Branch:  "refs/heads/feat/normalized",
		HeadSHA: headSHA,
	}); err != nil {
		t.Fatalf("PushBranch(refs/heads/...) error: %v", err)
	}
	if got := capturedArgs[len(capturedArgs)-1]; got != headSHA+":refs/heads/feat/normalized" {
		t.Errorf("refspec = %q, want %q", got, headSHA+":refs/heads/feat/normalized")
	}
}

func TestOSGitPusherRejectsProtectedBranchesBeforeInvokingGit(t *testing.T) {
	const headSHA = "abcdef0123456789abcdef0123456789abcdef01"
	calls := 0
	p, err := NewOSGitPusher(OSGitPusherConfig{
		RepoDir: "/tmp/repo",
		Runner: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			calls++
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewOSGitPusher() error: %v", err)
	}

	protected := []string{
		"main",
		"master",
		"MAIN",
		"MASTER",
		"refs/heads/main",
		"refs/heads/master",
		"release/v1",
		"release/2026-12",
		"RELEASE/hotfix",
		"refs/heads/release/v1.0",
	}
	for _, branch := range protected {
		err := p.PushBranch(context.Background(), PushRequest{
			Owner:   "g-latam",
			Repo:    "fragua",
			Branch:  branch,
			HeadSHA: headSHA,
		})
		if !errors.Is(err, ErrProtectedBranchForbidden) {
			t.Errorf("PushBranch(branch=%q) error = %v, want ErrProtectedBranchForbidden", branch, err)
		}
	}
	if calls != 0 {
		t.Fatalf("runner invoked %d times for protected branches, want 0", calls)
	}
}

func TestOSGitPusherRejectsFlagInjectionAndInvalidInputs(t *testing.T) {
	calls := 0
	p, err := NewOSGitPusher(OSGitPusherConfig{
		RepoDir: "/tmp/repo",
		Runner: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			calls++
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewOSGitPusher() error: %v", err)
	}

	validSHA := "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		name string
		req  PushRequest
	}{
		{
			name: "branch flag injection --force",
			req:  PushRequest{Owner: "g-latam", Repo: "fragua", Branch: "--force", HeadSHA: validSHA},
		},
		{
			name: "branch flag injection -u",
			req:  PushRequest{Owner: "g-latam", Repo: "fragua", Branch: "-u", HeadSHA: validSHA},
		},
		{
			name: "head sha flag injection --force",
			req:  PushRequest{Owner: "g-latam", Repo: "fragua", Branch: "feat/ok", HeadSHA: "--force"},
		},
		{
			name: "head sha flag injection -u",
			req:  PushRequest{Owner: "g-latam", Repo: "fragua", Branch: "feat/ok", HeadSHA: "-u"},
		},
		{
			name: "head sha non-hex",
			req:  PushRequest{Owner: "g-latam", Repo: "fragua", Branch: "feat/ok", HeadSHA: "not-a-valid-sha!"},
		},
		{
			name: "empty head sha",
			req:  PushRequest{Owner: "g-latam", Repo: "fragua", Branch: "feat/ok", HeadSHA: ""},
		},
		{
			name: "invalid owner",
			req:  PushRequest{Owner: "../bad", Repo: "fragua", Branch: "feat/ok", HeadSHA: validSHA},
		},
		{
			name: "invalid repo",
			req:  PushRequest{Owner: "g-latam", Repo: "bad/repo", Branch: "feat/ok", HeadSHA: validSHA},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := p.PushBranch(context.Background(), tc.req)
			if !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("PushBranch(%s) error = %v, want ErrInvalidRequest", tc.name, err)
			}
		})
	}
	if calls != 0 {
		t.Fatalf("runner invoked %d times for invalid inputs, want 0", calls)
	}
}

func TestOSGitPusherRedactsErrorsAndNeverLeaksTokens(t *testing.T) {
	const (
		secretToken = "ghp_superSecretPushToken9876543210abcdef"
		secretPass  = "ultra_secret_password_marker_999"
		headSHA     = "0123456789abcdef0123456789abcdef01234567"
	)

	p, err := NewOSGitPusher(OSGitPusherConfig{
		RepoDir: "/tmp/repo",
		Runner: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			out := "remote: Invalid credentials for https://bot:" + secretToken + "@github.com/g-latam/fragua.git\n" +
				"fatal: Authentication failed with " + secretPass
			return []byte(out), errors.New("exit status 128: " + secretToken + " " + secretPass)
		},
	})
	if err != nil {
		t.Fatalf("NewOSGitPusher() error: %v", err)
	}

	err = p.PushBranch(context.Background(), PushRequest{
		Owner:   "g-latam",
		Repo:    "fragua",
		Branch:  "feat/redact-test",
		HeadSHA: headSHA,
	})
	if !errors.Is(err, ErrGitPushFailed) {
		t.Fatalf("PushBranch() error = %v, want ErrGitPushFailed", err)
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Fatalf("error leaked secret token: %q", err.Error())
	}
	if strings.Contains(err.Error(), secretPass) {
		t.Fatalf("error leaked secret password: %q", err.Error())
	}

	// Context cancellation should wrap both ErrGitPushFailed and context.Canceled.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = p.PushBranch(ctx, PushRequest{
		Owner:   "g-latam",
		Repo:    "fragua",
		Branch:  "feat/cancel-test",
		HeadSHA: headSHA,
	})
	if !errors.Is(err, ErrGitPushFailed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled PushBranch() error = %v, want ErrGitPushFailed wrapping context.Canceled", err)
	}
}

func TestOSGitPusherRealLocalBareRemotePush(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not found in PATH")
	}

	tmp := t.TempDir()
	bareDir := filepath.Join(tmp, "remote.git")
	workDir := filepath.Join(tmp, "work")

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Fragua Test",
			"GIT_AUTHOR_EMAIL=test@fragua.local",
			"GIT_COMMITTER_NAME=Fragua Test",
			"GIT_COMMITTER_EMAIL=test@fragua.local",
			"GIT_TERMINAL_PROMPT=0",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	if err := os.MkdirAll(bareDir, 0o750); err != nil {
		t.Fatalf("mkdir bareDir: %v", err)
	}
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		t.Fatalf("mkdir workDir: %v", err)
	}

	runGit(bareDir, "init", "--bare")
	runGit(workDir, "init")
	runGit(workDir, "checkout", "-b", "feat/sh0-10-local-push")
	runGit(workDir, "remote", "add", "origin", bareDir)

	if err := os.WriteFile(filepath.Join(workDir, "hello.txt"), []byte("hello fragua\n"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	runGit(workDir, "add", "hello.txt")
	runGit(workDir, "commit", "-m", "feat: initial test commit")

	headSHA := runGit(workDir, "rev-parse", "HEAD")

	pusher, err := NewOSGitPusher(OSGitPusherConfig{
		RepoDir: workDir,
		Remote:  "origin",
	})
	if err != nil {
		t.Fatalf("NewOSGitPusher() error: %v", err)
	}

	if err := pusher.PushBranch(context.Background(), PushRequest{
		Owner:   "g-latam",
		Repo:    "fragua",
		Branch:  "feat/sh0-10-local-push",
		HeadSHA: headSHA,
	}); err != nil {
		t.Fatalf("PushBranch() to local bare remote failed: %v", err)
	}

	pushedSHA := runGit(bareDir, "rev-parse", "refs/heads/feat/sh0-10-local-push")
	if pushedSHA != headSHA {
		t.Fatalf("remote ref SHA = %q, want %q", pushedSHA, headSHA)
	}

	// Non-existent commit SHA must fail cleanly with ErrGitPushFailed.
	badSHA := "ffffffffffffffffffffffffffffffffffffffff"
	if err := pusher.PushBranch(context.Background(), PushRequest{
		Owner:   "g-latam",
		Repo:    "fragua",
		Branch:  "feat/sh0-10-local-push",
		HeadSHA: badSHA,
	}); !errors.Is(err, ErrGitPushFailed) {
		t.Fatalf("PushBranch(nonexistent sha) error = %v, want ErrGitPushFailed", err)
	}
}
