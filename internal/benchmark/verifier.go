package benchmark

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/g-latam/fragua/internal/sandbox"
)

const (
	defaultVerifyTimeout  = 60 * time.Second
	maxVerifyTimeout      = 5 * time.Minute
	defaultMaxSummaryByte = 4096
)

// VerifyResult captures the independent, post-execution test and lint verification
// verdict executed strictly outside the model/agent loop.
type VerifyResult struct {
	TestsPassed bool          `json:"tests_passed"`
	LintPassed  bool          `json:"lint_passed"`
	Duration    time.Duration `json:"duration"`
	Summary     string        `json:"summary"`
	ExitCode    int           `json:"exit_code"`
}

// Passed reports whether both tests and lint exited cleanly with code 0.
func (r VerifyResult) Passed() bool {
	return r.TestsPassed && r.LintPassed && r.ExitCode == 0
}

// Verifier defines the independent post-execution verification boundary.
type Verifier interface {
	Verify(ctx context.Context, workspaceDir string) (VerifyResult, error)
}

// NodeRepoVerifier executes `npm test` and `npm run lint` directly against an
// isolated workspace copy with a bounded timeout and scrubbed environment so
// agent-reported results never substitute for independent verification.
type NodeRepoVerifier struct {
	Timeout         time.Duration
	MaxSummaryBytes int
	NPMBinary       string
	NodeBinary      string
}

var _ Verifier = (*NodeRepoVerifier)(nil)

// NewNodeRepoVerifier constructs a NodeRepoVerifier with bounded timeout and summary limits.
func NewNodeRepoVerifier(timeout time.Duration) *NodeRepoVerifier {
	if timeout <= 0 || timeout > maxVerifyTimeout {
		timeout = defaultVerifyTimeout
	}
	return &NodeRepoVerifier{
		Timeout:         timeout,
		MaxSummaryBytes: defaultMaxSummaryByte,
	}
}

// Verify runs independent test and lint checks against workspaceDir using a clean
// scrubbed environment and bounded timeout. Normal test/lint failures return a
// VerifyResult with non-zero ExitCode and nil error; infrastructure or timeout
// failures return a non-nil error.
func (v *NodeRepoVerifier) Verify(ctx context.Context, workspaceDir string) (VerifyResult, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return VerifyResult{}, errors.New("benchmark verifier: workspaceDir must not be empty")
	}
	info, err := os.Stat(workspaceDir)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("benchmark verifier: stat workspace %q: %w", workspaceDir, err)
	}
	if !info.IsDir() {
		return VerifyResult{}, fmt.Errorf("benchmark verifier: workspace %q is not a directory", workspaceDir)
	}
	if _, err := os.Stat(filepath.Join(workspaceDir, "package.json")); err != nil {
		return VerifyResult{}, fmt.Errorf("benchmark verifier: package.json missing in %q: %w", workspaceDir, err)
	}

	npmBin, err := v.resolveBinary(v.NPMBinary, "npm")
	if err != nil {
		return VerifyResult{}, fmt.Errorf("benchmark verifier: resolve npm: %w", err)
	}
	nodeBin, _ := v.resolveBinary(v.NodeBinary, "node")

	tempHome, err := os.MkdirTemp("", "fragua-verify-home-*")
	if err != nil {
		return VerifyResult{}, fmt.Errorf("benchmark verifier: create temp home: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(tempHome)
	}()

	env, err := buildVerifierEnv(tempHome, npmBin, nodeBin)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("benchmark verifier: build clean env: %w", err)
	}

	timeout := v.Timeout
	if timeout <= 0 || timeout > maxVerifyTimeout {
		timeout = defaultVerifyTimeout
	}
	verifyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	testExit, testOut, testInfraErr := runScrubbedCmd(verifyCtx, workspaceDir, env, npmBin, "test")
	if testInfraErr != nil {
		return VerifyResult{
			TestsPassed: false,
			LintPassed:  false,
			Duration:    time.Since(start),
			Summary:     boundAndRedactSummary("test infra error: "+testInfraErr.Error(), v.maxSummaryBytes()),
			ExitCode:    testExit,
		}, testInfraErr
	}

	lintExit, lintOut, lintInfraErr := runScrubbedCmd(verifyCtx, workspaceDir, env, npmBin, "run", "lint")
	if lintInfraErr != nil {
		return VerifyResult{
			TestsPassed: testExit == 0,
			LintPassed:  false,
			Duration:    time.Since(start),
			Summary:     boundAndRedactSummary("lint infra error: "+lintInfraErr.Error(), v.maxSummaryBytes()),
			ExitCode:    lintExit,
		}, lintInfraErr
	}

	elapsed := time.Since(start)
	res := VerifyResult{
		TestsPassed: testExit == 0,
		LintPassed:  lintExit == 0,
		Duration:    elapsed,
		ExitCode:    0,
	}
	if testExit != 0 {
		res.ExitCode = testExit
	} else if lintExit != 0 {
		res.ExitCode = lintExit
	}

	var summary strings.Builder
	fmt.Fprintf(&summary, "tests=%s (exit=%d) lint=%s (exit=%d)",
		boolPassFail(res.TestsPassed), testExit, boolPassFail(res.LintPassed), lintExit)
	if !res.TestsPassed && strings.TrimSpace(testOut) != "" {
		fmt.Fprintf(&summary, "\n[test output]\n%s", strings.TrimSpace(testOut))
	}
	if !res.LintPassed && strings.TrimSpace(lintOut) != "" {
		fmt.Fprintf(&summary, "\n[lint output]\n%s", strings.TrimSpace(lintOut))
	}

	res.Summary = boundAndRedactSummary(summary.String(), v.maxSummaryBytes())
	return res, nil
}

func (v *NodeRepoVerifier) maxSummaryBytes() int {
	if v.MaxSummaryBytes <= 0 {
		return defaultMaxSummaryByte
	}
	return v.MaxSummaryBytes
}

func (v *NodeRepoVerifier) resolveBinary(override, fallback string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return override, nil
	}
	return exec.LookPath(fallback)
}

func buildVerifierEnv(tempHome, npmBin, nodeBin string) ([]string, error) {
	pathDirs := make([]string, 0, 6)
	seen := make(map[string]struct{}, 6)
	addDir := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" || dir == "." {
			return
		}
		if _, ok := seen[dir]; ok {
			return
		}
		seen[dir] = struct{}{}
		pathDirs = append(pathDirs, dir)
	}
	if npmBin != "" {
		addDir(filepath.Dir(npmBin))
	}
	if nodeBin != "" {
		addDir(filepath.Dir(nodeBin))
	}
	for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin"} {
		addDir(d)
	}

	env := []string{
		"PATH=" + strings.Join(pathDirs, string(os.PathListSeparator)),
		"HOME=" + tempHome,
		"TMPDIR=" + tempHome,
		"NODE_ENV=test",
		"NO_COLOR=1",
	}
	if err := sandbox.ValidateNoCredentials(env); err != nil {
		return nil, err
	}
	return env, nil
}

func runScrubbedCmd(ctx context.Context, dir string, env []string, bin string, args ...string) (int, string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env

	var combined bytes.Buffer
	cmd.Stdout = &combined
	cmd.Stderr = &combined

	err := cmd.Run()
	output := combined.String()
	if err == nil {
		return 0, output, nil
	}
	if ctx.Err() != nil {
		return -1, output, fmt.Errorf("command %s %v aborted: %w", bin, args, ctx.Err())
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), output, nil
	}
	return -1, output, fmt.Errorf("exec %s %v: %w", bin, args, err)
}

var summarySecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\bsk-(?:proj-|svcacct-|live-|test-|ant-)?[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`(?i)\bBearer[ \t]+[A-Za-z0-9._~+/-]{16,}=*`),
	regexp.MustCompile(`-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`),
	regexp.MustCompile(`\blin_api_[A-Za-z0-9]{16,}\b`),
}

func redactSummary(s string) string {
	out := s
	for _, re := range summarySecretPatterns {
		out = re.ReplaceAllString(out, "[REDACTED]")
	}
	return out
}

func boundAndRedactSummary(s string, maxBytes int) string {
	redacted := redactSummary(s)
	if maxBytes <= 0 || len(redacted) <= maxBytes {
		return redacted
	}
	suffix := "...[truncated]"
	limit := maxBytes - len(suffix)
	if limit <= 0 {
		return suffix[:min(len(suffix), maxBytes)]
	}
	end := limit
	for end > 0 && !utf8.RuneStart(redacted[end]) {
		end--
	}
	return redacted[:end] + suffix
}

func boolPassFail(ok bool) string {
	if ok {
		return "pass"
	}
	return "fail"
}
