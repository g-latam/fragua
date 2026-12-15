package publisher

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// ErrGitPushFailed is returned when host git push execution fails.
// Error messages intentionally omit raw git stdout/stderr to prevent credential leakage.
var ErrGitPushFailed = errors.New("publisher: git push failed")

var remoteCredsPattern = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^/\s:@]+:[^/\s@]+@`)

// GitCommandRunner executes a host git command and returns its combined output and error.
type GitCommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

// OSGitPusherConfig configures an OSGitPusher.
type OSGitPusherConfig struct {
	RepoDir   string
	Remote    string
	GitBinary string
	Runner    GitCommandRunner
}

// OSGitPusher implements GitPusher by invoking host git outside the sandbox boundary
// with strict non-protected branch enforcement, flag-injection prevention, and redacted errors.
type OSGitPusher struct {
	repoDir   string
	remote    string
	gitBinary string
	runner    GitCommandRunner
}

var _ GitPusher = (*OSGitPusher)(nil)

// NewOSGitPusher validates cfg and constructs an OSGitPusher.
func NewOSGitPusher(cfg OSGitPusherConfig) (*OSGitPusher, error) {
	repoDir := strings.TrimSpace(cfg.RepoDir)
	if repoDir == "" {
		return nil, fmt.Errorf("%w: repo_dir must not be empty", ErrInvalidRequest)
	}
	if strings.ContainsAny(repoDir, "\x00\r\n") || strings.HasPrefix(repoDir, "-") {
		return nil, fmt.Errorf("%w: invalid repo_dir", ErrInvalidRequest)
	}
	repoDir = filepath.Clean(repoDir)
	if strings.HasPrefix(repoDir, "-") {
		return nil, fmt.Errorf("%w: repo_dir must not start with '-'", ErrInvalidRequest)
	}

	remote := strings.TrimSpace(cfg.Remote)
	if remote == "" {
		remote = "origin"
	}
	if err := validateGitRemote(remote); err != nil {
		return nil, err
	}

	gitBin := strings.TrimSpace(cfg.GitBinary)
	if gitBin == "" {
		gitBin = "git"
	}
	if strings.HasPrefix(gitBin, "-") || strings.ContainsAny(gitBin, " \t\r\n\x00") {
		return nil, fmt.Errorf("%w: invalid git binary", ErrInvalidRequest)
	}

	runner := cfg.Runner
	if runner == nil {
		runner = defaultGitCommandRunner
	}

	return &OSGitPusher{
		repoDir:   repoDir,
		remote:    remote,
		gitBinary: gitBin,
		runner:    runner,
	}, nil
}

// PushBranch pushes req.HeadSHA to refs/heads/<branch> on the configured remote.
// It refuses protected branches (main, master, release/*, refs/heads/*) with
// ErrProtectedBranchForbidden before invoking git, never uses force/delete flags,
// and never echoes raw git output or credentials in errors.
func (p *OSGitPusher) PushBranch(ctx context.Context, req PushRequest) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateRepoOwnerAndName(req.Owner, req.Repo); err != nil {
		return err
	}
	if err := ValidateNonProtectedHeadBranch(req.Branch); err != nil {
		return err
	}
	if strings.HasPrefix(req.HeadSHA, "-") {
		return fmt.Errorf("%w: head_sha must not start with '-'", ErrInvalidRequest)
	}
	if err := ValidateCommitSHA(req.HeadSHA); err != nil {
		return err
	}

	branchShort := normalizeBranchShortName(req.Branch)
	if err := ValidateNonProtectedHeadBranch(branchShort); err != nil {
		return err
	}
	refspec := req.HeadSHA + ":refs/heads/" + branchShort
	if strings.HasPrefix(refspec, "-") || strings.HasPrefix(refspec, "+") {
		return fmt.Errorf("%w: unsafe git refspec", ErrInvalidRequest)
	}

	args := []string{"-C", p.repoDir, "push", "--no-verify", p.remote, refspec}
	if _, err := p.runner(ctx, p.gitBinary, args...); err != nil {
		return mapGitPushError(ctx, err, req.Owner, req.Repo, branchShort)
	}
	return nil
}

func validateGitRemote(remote string) error {
	if strings.HasPrefix(remote, "-") {
		return fmt.Errorf("%w: git remote must not start with '-'", ErrInvalidRequest)
	}
	if strings.ContainsAny(remote, " \t\r\n\x00") {
		return fmt.Errorf("%w: git remote must not contain whitespace or control characters", ErrInvalidRequest)
	}
	for i := 0; i < len(remote); i++ {
		if remote[i] < 0x20 || remote[i] == 0x7f {
			return fmt.Errorf("%w: git remote contains control character", ErrInvalidRequest)
		}
	}
	if remoteCredsPattern.MatchString(remote) {
		// Never reflect the remote string because it contains embedded credentials.
		return fmt.Errorf("%w: git remote URL must not contain embedded credentials", ErrInvalidRequest)
	}
	return nil
}

func defaultGitCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	return cmd.CombinedOutput()
}

func mapGitPushError(ctx context.Context, err error, owner, repo, branch string) error {
	// Never include raw command stdout/stderr or runner error strings to prevent leaking credentials.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: timed out pushing %s/%s branch %q: %w", ErrGitPushFailed, owner, repo, branch, context.DeadlineExceeded)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("%w: canceled pushing %s/%s branch %q: %w", ErrGitPushFailed, owner, repo, branch, context.Canceled)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Errorf("%w: git exited with code %d pushing %s/%s branch %q (output redacted)",
			ErrGitPushFailed, exitErr.ExitCode(), owner, repo, branch)
	}
	return fmt.Errorf("%w: push failed for %s/%s branch %q (output redacted)", ErrGitPushFailed, owner, repo, branch)
}
