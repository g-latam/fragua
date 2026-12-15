package publisher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultGitHubBaseURL is the GitHub REST API v3 endpoint.
	DefaultGitHubBaseURL = "https://api.github.com"
	// DefaultGitHubTimeout caps outbound HTTP calls when no custom HTTPClient is provided.
	DefaultGitHubTimeout = 30 * time.Second
	// DefaultUserAgent identifies Fragua's publisher client.
	DefaultUserAgent      = "fragua-publisher/0.1"
	maxGitHubRespBytes    = 4 << 20 // 4 MiB safety cap
	githubAPIVersionValue = "2022-11-28"
)

// Sentinel errors returned by GitHub client and branch/repo validation.
var (
	ErrInvalidRequest           = errors.New("publisher: invalid request")
	ErrProtectedBranchForbidden = errors.New("publisher: protected branch is forbidden as head/push target")
	ErrUnauthorizedRepo         = errors.New("publisher: target repository is not authorized")
	ErrGitHubAuth               = errors.New("publisher: github authentication or authorization rejected")
	ErrGitHubRateLimited        = errors.New("publisher: github rate limit exceeded")
	ErrGitHubUnavailable        = errors.New("publisher: github API unavailable or returned invalid response")
	ErrCheckSHAMismatch         = errors.New("publisher: github check-run head_sha does not match requested commit sha")
)

// GitHubClient defines the strictly bounded GitHub operations allowed for Fragua's publisher.
// By design, this contract NEVER includes any pull-request merge operation.
type GitHubClient interface {
	CreatePullRequest(ctx context.Context, req CreatePRRequest) (PullRequestRef, error)
	GetCommitChecks(ctx context.Context, owner, repo, sha string) (CommitChecks, error)
}

// GitHubConfig configures HTTPGitHubClient.
type GitHubConfig struct {
	BaseURL    string
	Token      string
	HTTPClient *http.Client
	UserAgent  string
}

// CreatePRRequest holds parameters to open a pull request from a non-protected head branch.
type CreatePRRequest struct {
	Owner string
	Repo  string
	Title string
	Body  string
	Head  string
	Base  string
	Draft bool
}

// PullRequestRef summarizes an opened pull request returned by GitHub.
type PullRequestRef struct {
	Number     int    `json:"number"`
	URL        string `json:"url"`
	State      string `json:"state"`
	HeadBranch string `json:"head_branch"`
	HeadSHA    string `json:"head_sha"`
	BaseBranch string `json:"base_branch"`
	Draft      bool   `json:"draft"`
}

// CheckRun represents a single GitHub Actions / Checks API check-run for a commit SHA.
type CheckRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
	HeadSHA    string `json:"head_sha"`
}

// CommitChecks holds the GitHub check-runs returned for an exact commit SHA.
type CommitChecks struct {
	Owner      string     `json:"owner"`
	Repo       string     `json:"repo"`
	HeadSHA    string     `json:"head_sha"`
	TotalCount int        `json:"total_count"`
	CheckRuns  []CheckRun `json:"check_runs"`
}

// HTTPGitHubClient implements GitHubClient over stdlib net/http.
// It intentionally exposes no merge method.
type HTTPGitHubClient struct {
	baseURL    string
	token      string
	userAgent  string
	httpClient *http.Client
}

// NewHTTPGitHubClient validates cfg and returns an HTTPGitHubClient.
func NewHTTPGitHubClient(cfg GitHubConfig) (*HTTPGitHubClient, error) {
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, fmt.Errorf("%w: github token must not be empty", ErrInvalidRequest)
	}

	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultGitHubBaseURL
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("%w: github base URL must be a valid http or https URL", ErrInvalidRequest)
	}

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: DefaultGitHubTimeout}
	}

	userAgent := strings.TrimSpace(cfg.UserAgent)
	if userAgent == "" {
		userAgent = DefaultUserAgent
	}

	return &HTTPGitHubClient{
		baseURL:    baseURL,
		token:      token,
		userAgent:  userAgent,
		httpClient: client,
	}, nil
}

// CreatePullRequest opens a pull request from a non-protected head branch into base.
func (c *HTTPGitHubClient) CreatePullRequest(ctx context.Context, req CreatePRRequest) (PullRequestRef, error) {
	if err := validateRepoOwnerAndName(req.Owner, req.Repo); err != nil {
		return PullRequestRef{}, err
	}
	if strings.TrimSpace(req.Title) == "" {
		return PullRequestRef{}, fmt.Errorf("%w: pull request title must not be empty", ErrInvalidRequest)
	}
	if err := ValidateNonProtectedHeadBranch(req.Head); err != nil {
		return PullRequestRef{}, err
	}
	if err := ValidateBranchName(req.Base); err != nil {
		return PullRequestRef{}, err
	}
	if normalizeBranchShortName(req.Head) == normalizeBranchShortName(req.Base) {
		return PullRequestRef{}, fmt.Errorf("%w: head and base branches must differ (%q)", ErrInvalidRequest, req.Head)
	}

	payload := struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Draft bool   `json:"draft"`
	}{
		Title: strings.TrimSpace(req.Title),
		Body:  req.Body,
		Head:  strings.TrimSpace(req.Head),
		Base:  strings.TrimSpace(req.Base),
		Draft: req.Draft,
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return PullRequestRef{}, fmt.Errorf("%w: marshal pull request payload: %v", ErrInvalidRequest, err)
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls",
		c.baseURL, url.PathEscape(req.Owner), url.PathEscape(req.Repo))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return PullRequestRef{}, fmt.Errorf("%w: build request: %v", ErrInvalidRequest, err)
	}
	c.setHeaders(httpReq, true)

	respBytes, err := c.doJSONRequest(httpReq)
	if err != nil {
		return PullRequestRef{}, err
	}

	var parsed struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		State   string `json:"state"`
		Draft   bool   `json:"draft"`
		Head    struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return PullRequestRef{}, fmt.Errorf("%w: decode pull request response", ErrGitHubUnavailable)
	}
	if parsed.Number <= 0 || strings.TrimSpace(parsed.HTMLURL) == "" {
		return PullRequestRef{}, fmt.Errorf("%w: pull request response missing number or html_url", ErrGitHubUnavailable)
	}

	return PullRequestRef{
		Number:     parsed.Number,
		URL:        parsed.HTMLURL,
		State:      parsed.State,
		HeadBranch: parsed.Head.Ref,
		HeadSHA:    parsed.Head.SHA,
		BaseBranch: parsed.Base.Ref,
		Draft:      parsed.Draft,
	}, nil
}

// GetCommitChecks queries GitHub check-runs for the exact commit sha and verifies every
// returned check-run matches sha.
func (c *HTTPGitHubClient) GetCommitChecks(ctx context.Context, owner, repo, sha string) (CommitChecks, error) {
	if err := validateRepoOwnerAndName(owner, repo); err != nil {
		return CommitChecks{}, err
	}
	if err := ValidateCommitSHA(sha); err != nil {
		return CommitChecks{}, err
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s/check-runs?per_page=100",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return CommitChecks{}, fmt.Errorf("%w: build request: %v", ErrInvalidRequest, err)
	}
	c.setHeaders(httpReq, false)

	respBytes, err := c.doJSONRequest(httpReq)
	if err != nil {
		return CommitChecks{}, err
	}

	var parsed struct {
		TotalCount int `json:"total_count"`
		CheckRuns  []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
			HeadSHA    string `json:"head_sha"`
		} `json:"check_runs"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return CommitChecks{}, fmt.Errorf("%w: decode check-runs response", ErrGitHubUnavailable)
	}
	if parsed.TotalCount < 0 || parsed.TotalCount < len(parsed.CheckRuns) {
		return CommitChecks{}, fmt.Errorf("%w: inconsistent check-runs total_count %d for %d runs",
			ErrGitHubUnavailable, parsed.TotalCount, len(parsed.CheckRuns))
	}

	runs := make([]CheckRun, 0, len(parsed.CheckRuns))
	for _, raw := range parsed.CheckRuns {
		if raw.HeadSHA != sha {
			return CommitChecks{}, fmt.Errorf("%w: check %q reported head_sha %q, want %q",
				ErrCheckSHAMismatch, raw.Name, raw.HeadSHA, sha)
		}
		runs = append(runs, CheckRun{
			ID:         raw.ID,
			Name:       raw.Name,
			Status:     raw.Status,
			Conclusion: raw.Conclusion,
			HTMLURL:    raw.HTMLURL,
			HeadSHA:    raw.HeadSHA,
		})
	}

	return CommitChecks{
		Owner:      owner,
		Repo:       repo,
		HeadSHA:    sha,
		TotalCount: parsed.TotalCount,
		CheckRuns:  runs,
	}, nil
}

func (c *HTTPGitHubClient) setHeaders(req *http.Request, hasBody bool) {
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersionValue)
	req.Header.Set("User-Agent", c.userAgent)
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}
}

func (c *HTTPGitHubClient) doJSONRequest(req *http.Request) ([]byte, error) {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, mapGitHubTransportError(req.Context(), err, "github transport failed")
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubRespBytes))
	if err != nil {
		return nil, mapGitHubTransportError(req.Context(), err, "read github response failed")
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return body, nil
	}

	return nil, mapGitHubHTTPError(resp.StatusCode, resp.Header)
}

func mapGitHubTransportError(ctx context.Context, err error, fallback string) error {
	// Never include raw transport errors or URLs to avoid leaking tokens or host details.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: github request timed out: %w", ErrGitHubUnavailable, context.DeadlineExceeded)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("%w: github request timed out: %w", ErrGitHubUnavailable, context.DeadlineExceeded)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("%w: github request canceled: %w", ErrGitHubUnavailable, context.Canceled)
	}
	return fmt.Errorf("%w: %s", ErrGitHubUnavailable, fallback)
}

func mapGitHubHTTPError(status int, headers http.Header) error {
	// Never echo raw HTTP response bodies or tokens in errors.
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("%w (HTTP %d)", ErrGitHubAuth, status)
	case status == http.StatusTooManyRequests:
		if retryAfter := strings.TrimSpace(headers.Get("Retry-After")); retryAfter != "" {
			if secs, err := strconv.Atoi(retryAfter); err == nil && secs >= 0 {
				return fmt.Errorf("%w (HTTP 429, retry-after=%ds)", ErrGitHubRateLimited, secs)
			}
		}
		return fmt.Errorf("%w (HTTP 429)", ErrGitHubRateLimited)
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: github rejected request (HTTP %d)", ErrInvalidRequest, status)
	default:
		return fmt.Errorf("%w (HTTP %d)", ErrGitHubUnavailable, status)
	}
}

// ParseTargetRepo validates and splits a GitHub target repository string in "owner/repo" format.
func ParseTargetRepo(target string) (owner, repo string, err error) {
	trimmed := strings.TrimSpace(target)
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("%w: target repo %q must be in owner/repo format", ErrInvalidRequest, target)
	}
	if err := validateRepoOwnerAndName(parts[0], parts[1]); err != nil {
		return "", "", err
	}
	return parts[0], parts[1], nil
}

func validateRepoOwnerAndName(owner, repo string) error {
	if err := validateRepoSegment("owner", owner); err != nil {
		return err
	}
	if err := validateRepoSegment("repo", repo); err != nil {
		return err
	}
	return nil
}

func validateRepoSegment(field, value string) error {
	if value == "" || len(value) > 100 {
		return fmt.Errorf("%w: %s must be 1..100 characters", ErrInvalidRequest, field)
	}
	if value == "." || value == ".." || strings.Contains(value, "..") {
		return fmt.Errorf("%w: %s contains forbidden sequence", ErrInvalidRequest, field)
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !isAlphaNum && b != '-' && b != '_' && b != '.' {
			return fmt.Errorf("%w: %s contains invalid character %q", ErrInvalidRequest, field, b)
		}
	}
	return nil
}

// ValidateNonProtectedHeadBranch validates branch and rejects protected branches
// (main, master, release/*, and their refs/heads/* forms) with ErrProtectedBranchForbidden.
func ValidateNonProtectedHeadBranch(branch string) error {
	if err := ValidateBranchName(branch); err != nil {
		return err
	}
	if isProtectedBranch(branch) {
		return fmt.Errorf("%w: branch %q cannot be pushed or used as PR head", ErrProtectedBranchForbidden, branch)
	}
	return nil
}

// ValidateBranchName verifies branch is a safe, non-empty git branch reference.
func ValidateBranchName(branch string) error {
	trimmed := strings.TrimSpace(branch)
	if trimmed == "" {
		return fmt.Errorf("%w: branch name must not be empty", ErrInvalidRequest)
	}
	if trimmed != branch {
		return fmt.Errorf("%w: branch name must not have leading/trailing whitespace", ErrInvalidRequest)
	}
	if strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "/") || strings.HasSuffix(trimmed, "/") || strings.HasSuffix(trimmed, ".") {
		return fmt.Errorf("%w: invalid branch name %q", ErrInvalidRequest, branch)
	}
	if strings.Contains(trimmed, "..") || strings.Contains(trimmed, "@{") || strings.ContainsAny(trimmed, " \t\r\n\\~^:?*[") {
		return fmt.Errorf("%w: unsafe characters in branch name %q", ErrInvalidRequest, branch)
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f {
			return fmt.Errorf("%w: control character in branch name", ErrInvalidRequest)
		}
	}
	return nil
}

func isProtectedBranch(branch string) bool {
	lower := strings.ToLower(strings.TrimSpace(branch))
	short := strings.TrimPrefix(lower, "refs/heads/")
	switch {
	case short == "main", short == "master":
		return true
	case strings.HasPrefix(short, "release/"):
		return true
	default:
		return false
	}
}

func normalizeBranchShortName(branch string) string {
	trimmed := strings.TrimSpace(branch)
	if strings.HasPrefix(strings.ToLower(trimmed), "refs/heads/") {
		return trimmed[len("refs/heads/"):]
	}
	return trimmed
}

// ValidateCommitSHA verifies sha is a valid lowercase/uppercase hex git commit hash (7..64 hex chars).
func ValidateCommitSHA(sha string) error {
	if len(sha) < 7 || len(sha) > 64 {
		return fmt.Errorf("%w: commit sha must be 7..64 hex characters", ErrInvalidRequest)
	}
	for i := 0; i < len(sha); i++ {
		c := sha[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return fmt.Errorf("%w: commit sha contains non-hex character", ErrInvalidRequest)
		}
	}
	return nil
}
