package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/g-latam/fragua/internal/state"
)

// ErrPublishNotApproved is returned whenever a publish attempt lacks a valid,
// out-of-prompt human publish approval matching the exact DiffSHA and HeadSHA.
var ErrPublishNotApproved = errors.New("publisher: valid human publish approval required for exact diff and head SHA")

// ErrPublishReconciliationRequired is returned when an attempt still has unresolved
// uncertain operations (such as an ambiguous prior PR creation) and human
// reconciliation is required before retrying publication.
var ErrPublishReconciliationRequired = errors.New("publisher: unresolved uncertain operation requires human reconciliation before retry")

// PushRequest describes a non-protected branch push executed outside the sandbox.
type PushRequest struct {
	Owner   string
	Repo    string
	Branch  string
	HeadSHA string
}

// GitPusher abstracts pushing a non-main feature branch to a git remote.
type GitPusher interface {
	PushBranch(ctx context.Context, req PushRequest) error
}

// PublisherOption configures a Publisher.
type PublisherOption func(*Publisher)

// WithClock injects a deterministic clock for artifact and evidence timestamps.
func WithClock(fn func() time.Time) PublisherOption {
	return func(p *Publisher) {
		if fn != nil {
			p.clock = fn
		}
	}
}

// WithActor sets the audit actor recorded on durable store mutations.
func WithActor(actor string) PublisherOption {
	return func(p *Publisher) {
		if trimmed := strings.TrimSpace(actor); trimmed != "" {
			p.actor = trimmed
		}
	}
}

// WithAllowedRepos restricts publication and CI queries strictly to the allowlisted
// "owner/repo" targets (case-insensitive). Passing an empty list denies all repositories.
func WithAllowedRepos(repos ...string) PublisherOption {
	return func(p *Publisher) {
		p.enforceAllowedRepos = true
		p.rawAllowedRepos = append([]string(nil), repos...)
	}
}

// Publisher coordinates authorized pull-request publication and independent CI evidence
// collection strictly outside the agent prompt and sandbox boundary.
type Publisher struct {
	store               *state.FileStore
	pusher              GitPusher
	github              GitHubClient
	clock               func() time.Time
	actor               string
	enforceAllowedRepos bool
	rawAllowedRepos     []string
	allowedRepos        map[string]struct{}
}

// NewPublisher constructs a Publisher backed by durable state, a GitPusher, and a GitHubClient.
func NewPublisher(store *state.FileStore, pusher GitPusher, github GitHubClient, opts ...PublisherOption) (*Publisher, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: state store must not be nil", ErrInvalidRequest)
	}
	if pusher == nil {
		return nil, fmt.Errorf("%w: git pusher must not be nil", ErrInvalidRequest)
	}
	if github == nil {
		return nil, fmt.Errorf("%w: github client must not be nil", ErrInvalidRequest)
	}

	p := &Publisher{
		store:  store,
		pusher: pusher,
		github: github,
		clock:  func() time.Time { return time.Now().UTC() },
		actor:  "publisher",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	if p.enforceAllowedRepos {
		p.allowedRepos = make(map[string]struct{}, len(p.rawAllowedRepos))
		for _, raw := range p.rawAllowedRepos {
			owner, repo, err := ParseTargetRepo(raw)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid allowed repo %q: %v", ErrInvalidRequest, raw, err)
			}
			p.allowedRepos[strings.ToLower(owner+"/"+repo)] = struct{}{}
		}
	}
	return p, nil
}

func (p *Publisher) checkRepoAuthorized(owner, repo string) error {
	if !p.enforceAllowedRepos {
		return nil
	}
	key := strings.ToLower(owner + "/" + repo)
	if _, ok := p.allowedRepos[key]; !ok {
		return fmt.Errorf("%w: %s/%s is not in authorized repository allowlist", ErrUnauthorizedRepo, owner, repo)
	}
	return nil
}

// PublishRequest carries the inputs required to push an approved feature branch and open a PR.
type PublishRequest struct {
	ProjectID   state.ProjectID
	TaskID      state.TaskID
	AttemptID   state.AttemptID
	TargetRepo  string // "owner/repo"
	HeadBranch  string // must NOT be a protected branch
	BaseBranch  string // e.g. "main"
	Title       string
	Body        string
	Draft       bool
	DiffSHA     string
	HeadSHA     string
	DiffPayload string
	DiffPackage *DiffPackage
}

// PublishResult summarizes a completed authorized pull-request publication.
type PublishResult struct {
	PR            PullRequestRef   `json:"pr"`
	UncertainOpID string           `json:"uncertain_op_id"`
	Artifact      state.Artifact   `json:"artifact"`
	CIStatus      state.CIStatus   `json:"ci_status"`
	ApprovalID    state.ApprovalID `json:"approval_id"`
}

// LocalTestReport captures agent-reported local test output separately from independent CI.
// Authoritative is always forced to false: local reports never override GitHub CI status.
type LocalTestReport struct {
	Status        string `json:"status"`
	Command       string `json:"command,omitempty"`
	Summary       string `json:"summary,omitempty"`
	ReportedBy    string `json:"reported_by,omitempty"`
	Authoritative bool   `json:"authoritative"`
}

// CollectCIRequest carries inputs for querying independent GitHub CI checks for an exact commit SHA.
type CollectCIRequest struct {
	ProjectID       state.ProjectID
	TaskID          state.TaskID
	TargetRepo      string // "owner/repo"
	HeadSHA         string
	LocalTestReport *LocalTestReport
}

// CIEvidence records the independent GitHub CI verdict alongside any non-authoritative local report.
type CIEvidence struct {
	TargetRepo      string           `json:"target_repo"`
	HeadSHA         string           `json:"head_sha"`
	CIStatus        state.CIStatus   `json:"ci_status"`
	Checks          []CheckRun       `json:"checks"`
	LocalTestReport *LocalTestReport `json:"local_test_report,omitempty"`
	Artifact        state.Artifact   `json:"artifact"`
	CollectedAt     time.Time        `json:"collected_at"`
}

// PublishAuthorizedPR verifies target repo/branch safety, durable out-of-prompt human publish
// approval bound to exact DiffSHA and HeadSHA, and zero secret leakage before recording an
// uncertain operation, pushing the branch, opening the PR, resolving the uncertain op,
// attaching a redacted PR artifact, and setting CIStatus to pending (never setting acceptance).
func (p *Publisher) PublishAuthorizedPR(ctx context.Context, req PublishRequest) (PublishResult, error) {
	if err := req.ProjectID.Validate(); err != nil {
		return PublishResult{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	if err := req.TaskID.Validate(); err != nil {
		return PublishResult{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}

	owner, repo, err := ParseTargetRepo(req.TargetRepo)
	if err != nil {
		return PublishResult{}, err
	}
	if err := p.checkRepoAuthorized(owner, repo); err != nil {
		return PublishResult{}, err
	}
	if err := ValidateNonProtectedHeadBranch(req.HeadBranch); err != nil {
		return PublishResult{}, err
	}
	if err := ValidateBranchName(req.BaseBranch); err != nil {
		return PublishResult{}, err
	}
	if normalizeBranchShortName(req.HeadBranch) == normalizeBranchShortName(req.BaseBranch) {
		return PublishResult{}, fmt.Errorf("%w: head and base branches must differ", ErrInvalidRequest)
	}
	if strings.TrimSpace(req.Title) == "" {
		return PublishResult{}, fmt.Errorf("%w: PR title must not be empty", ErrInvalidRequest)
	}
	if strings.TrimSpace(req.DiffSHA) == "" {
		return PublishResult{}, fmt.Errorf("%w: diff_sha must not be empty", ErrInvalidRequest)
	}
	if err := ValidateCommitSHA(req.HeadSHA); err != nil {
		return PublishResult{}, err
	}
	if req.DiffPackage != nil && req.DiffPackage.DiffSHA != req.DiffSHA {
		return PublishResult{}, fmt.Errorf("%w: DiffPackage.DiffSHA does not match req.DiffSHA", ErrInvalidRequest)
	}
	if req.DiffPayload == "" && req.DiffPackage == nil {
		return PublishResult{}, fmt.Errorf("%w: diff payload or DiffPackage is required for secret scanning", ErrInvalidRequest)
	}

	task, err := p.store.GetTask(req.ProjectID, req.TaskID)
	if err != nil {
		return PublishResult{}, err
	}

	approvalID, err := verifyPublishApproval(task, req.DiffSHA, req.HeadSHA)
	if err != nil {
		return PublishResult{}, err
	}

	attempt, err := resolvePublishAttempt(task, req.AttemptID)
	if err != nil {
		return PublishResult{}, err
	}
	if attempt.HasUnresolvedUncertainOps() {
		return PublishResult{}, fmt.Errorf("%w: %w: attempt %s has unresolved uncertain operations",
			ErrPublishReconciliationRequired, state.ErrUnresolvedUncertainOp, attempt.ID)
	}

	// Scan diff payload and PR metadata for secrets before any side effects or uncertain ops.
	if req.DiffPayload != "" {
		if err := scanTextWithLocation("diff_payload", req.DiffPayload); err != nil {
			return PublishResult{}, err
		}
	}
	if req.DiffPackage != nil {
		if err := scanTextWithLocation("diff_package", req.DiffPackage.Patch); err != nil {
			return PublishResult{}, err
		}
	}
	if err := scanTextWithLocation("pr_title", req.Title); err != nil {
		return PublishResult{}, err
	}
	if err := scanTextWithLocation("pr_body", req.Body); err != nil {
		return PublishResult{}, err
	}

	opID := fmt.Sprintf("publish-pr-%d", len(attempt.UncertainOps)+1)
	intent := fmt.Sprintf("push %s/%s:%s@%s and open PR into %s", owner, repo, req.HeadBranch, req.HeadSHA, req.BaseBranch)
	if _, err := p.store.RecordUncertainOp(req.ProjectID, req.TaskID, attempt.ID, state.UncertainOperation{
		ID:      opID,
		Kind:    "publish_pr",
		Intent:  intent,
		Outcome: state.OutcomeUnknown,
	}, p.actor); err != nil {
		return PublishResult{}, fmt.Errorf("record publish uncertain op: %w", err)
	}

	if err := p.pusher.PushBranch(ctx, PushRequest{
		Owner:   owner,
		Repo:    repo,
		Branch:  req.HeadBranch,
		HeadSHA: req.HeadSHA,
	}); err != nil {
		return PublishResult{}, fmt.Errorf("push feature branch %s: %w", req.HeadBranch, err)
	}

	pr, err := p.github.CreatePullRequest(ctx, CreatePRRequest{
		Owner: owner,
		Repo:  repo,
		Title: req.Title,
		Body:  req.Body,
		Head:  req.HeadBranch,
		Base:  req.BaseBranch,
		Draft: req.Draft,
	})
	if err != nil {
		return PublishResult{}, err
	}

	notes := fmt.Sprintf("opened PR #%d (%s) for %s@%s", pr.Number, pr.URL, req.HeadBranch, req.HeadSHA)
	if _, err := p.store.ResolveUncertainOp(req.ProjectID, req.TaskID, attempt.ID, opID, state.OutcomeConfirmedApplied, notes, p.actor); err != nil {
		return PublishResult{}, fmt.Errorf("resolve publish uncertain op: %w", err)
	}

	now := p.clock().UTC()
	prMeta := map[string]any{
		"target_repo": owner + "/" + repo,
		"pr_number":   pr.Number,
		"pr_url":      pr.URL,
		"state":       pr.State,
		"head_branch": req.HeadBranch,
		"base_branch": req.BaseBranch,
		"head_sha":    req.HeadSHA,
		"diff_sha":    req.DiffSHA,
		"approval_id": string(approvalID),
		"published":   now.Format(time.RFC3339),
	}
	metaBytes, err := json.Marshal(prMeta)
	if err != nil {
		return PublishResult{}, fmt.Errorf("marshal redacted PR artifact: %w", err)
	}

	artifactID := nextUniqueArtifactID(task.Artifacts, fmt.Sprintf("pr-%d", pr.Number))
	artifact, err := p.store.AttachArtifact(req.ProjectID, req.TaskID, state.Artifact{
		ID:        artifactID,
		Kind:      "pull_request",
		Path:      fmt.Sprintf("artifacts/%s.json", artifactID),
		SHA256:    state.ComputeSHA256(metaBytes),
		SizeBytes: int64(len(metaBytes)),
		Redacted:  true,
		CreatedAt: now,
	}, p.actor)
	if err != nil {
		return PublishResult{}, fmt.Errorf("attach PR artifact: %w", err)
	}

	// Update ONLY CIStatus to pending. Publishing NEVER sets AcceptanceStatus to accepted.
	if _, err := p.store.UpdateCIStatus(req.ProjectID, req.TaskID, state.CIPending, p.actor); err != nil {
		return PublishResult{}, fmt.Errorf("update CI status to pending: %w", err)
	}

	return PublishResult{
		PR:            pr,
		UncertainOpID: opID,
		Artifact:      artifact,
		CIStatus:      state.CIPending,
		ApprovalID:    approvalID,
	}, nil
}

// CollectCIEvidence queries independent GitHub check-runs for exact HeadSHA, aggregates
// state.CIStatus strictly from GitHub checks (never allowing agent-reported local tests to
// override CI), persists UpdateCIStatus without modifying ExecutionStatus or AcceptanceStatus,
// and attaches a redacted CI evidence artifact.
func (p *Publisher) CollectCIEvidence(ctx context.Context, req CollectCIRequest) (CIEvidence, error) {
	if err := req.ProjectID.Validate(); err != nil {
		return CIEvidence{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	if err := req.TaskID.Validate(); err != nil {
		return CIEvidence{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	owner, repo, err := ParseTargetRepo(req.TargetRepo)
	if err != nil {
		return CIEvidence{}, err
	}
	if err := p.checkRepoAuthorized(owner, repo); err != nil {
		return CIEvidence{}, err
	}
	if err := ValidateCommitSHA(req.HeadSHA); err != nil {
		return CIEvidence{}, err
	}

	task, err := p.store.GetTask(req.ProjectID, req.TaskID)
	if err != nil {
		return CIEvidence{}, err
	}
	if task.HeadSHA != "" && task.HeadSHA != req.HeadSHA {
		return CIEvidence{}, fmt.Errorf("%w: requested head_sha %q does not match task head_sha %q",
			ErrCheckSHAMismatch, req.HeadSHA, task.HeadSHA)
	}

	commitChecks, err := p.github.GetCommitChecks(ctx, owner, repo, req.HeadSHA)
	if err != nil {
		return CIEvidence{}, err
	}
	if commitChecks.HeadSHA != req.HeadSHA {
		return CIEvidence{}, fmt.Errorf("%w: commit checks response head_sha %q != requested %q",
			ErrCheckSHAMismatch, commitChecks.HeadSHA, req.HeadSHA)
	}
	for _, run := range commitChecks.CheckRuns {
		if run.HeadSHA != req.HeadSHA {
			return CIEvidence{}, fmt.Errorf("%w: check %q head_sha %q != requested %q",
				ErrCheckSHAMismatch, run.Name, run.HeadSHA, req.HeadSHA)
		}
	}

	// Independent GitHub CI status is computed strictly from GitHub check-runs.
	ciStatus := AggregateCIStatus(commitChecks.CheckRuns)

	var localCopy *LocalTestReport
	if req.LocalTestReport != nil {
		cp := *req.LocalTestReport
		cp.Authoritative = false
		localCopy = &cp
	}

	now := p.clock().UTC()
	redactedChecks := make([]map[string]any, 0, len(commitChecks.CheckRuns))
	for _, run := range commitChecks.CheckRuns {
		redactedChecks = append(redactedChecks, map[string]any{
			"name":       run.Name,
			"status":     run.Status,
			"conclusion": run.Conclusion,
			"html_url":   run.HTMLURL,
			"head_sha":   run.HeadSHA,
		})
	}
	evidencePayload := map[string]any{
		"target_repo":  owner + "/" + repo,
		"head_sha":     req.HeadSHA,
		"ci_status":    string(ciStatus),
		"total_checks": len(commitChecks.CheckRuns),
		"checks":       redactedChecks,
		"collected_at": now.Format(time.RFC3339),
	}
	if localCopy != nil {
		evidencePayload["local_test_report"] = map[string]any{
			"status":        localCopy.Status,
			"reported_by":   localCopy.ReportedBy,
			"authoritative": false,
		}
	}

	evidenceBytes, err := json.Marshal(evidencePayload)
	if err != nil {
		return CIEvidence{}, fmt.Errorf("marshal redacted CI evidence: %w", err)
	}

	// Update ONLY CIStatus (leaves ExecutionStatus and AcceptanceStatus untouched).
	if _, err := p.store.UpdateCIStatus(req.ProjectID, req.TaskID, ciStatus, p.actor); err != nil {
		return CIEvidence{}, fmt.Errorf("update CI status: %w", err)
	}

	shortSHA := req.HeadSHA
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	artifactID := nextUniqueArtifactID(task.Artifacts, "ci-"+shortSHA)
	artifact, err := p.store.AttachArtifact(req.ProjectID, req.TaskID, state.Artifact{
		ID:        artifactID,
		Kind:      "ci_evidence",
		Path:      fmt.Sprintf("artifacts/%s.json", artifactID),
		SHA256:    state.ComputeSHA256(evidenceBytes),
		SizeBytes: int64(len(evidenceBytes)),
		Redacted:  true,
		CreatedAt: now,
	}, p.actor)
	if err != nil {
		return CIEvidence{}, fmt.Errorf("attach CI evidence artifact: %w", err)
	}

	return CIEvidence{
		TargetRepo:      owner + "/" + repo,
		HeadSHA:         req.HeadSHA,
		CIStatus:        ciStatus,
		Checks:          append([]CheckRun(nil), commitChecks.CheckRuns...),
		LocalTestReport: localCopy,
		Artifact:        artifact,
		CollectedAt:     now,
	}, nil
}

// AggregateCIStatus deterministically maps a commit's GitHub check-runs into state.CIStatus:
//   - passed: only when >= 1 check exists and all are completed with success, neutral, or skipped
//   - failed: if any completed check has failure, timed_out, or cancelled
//   - error:  if any check has action_required, startup_failure, or an unrecognized status/conclusion
//   - pending: if 0 checks exist or any check is queued/in_progress/waiting/requested/pending
func AggregateCIStatus(checks []CheckRun) state.CIStatus {
	if len(checks) == 0 {
		return state.CIPending
	}

	var (
		hasFailed  bool
		hasError   bool
		hasPending bool
	)

	for _, run := range checks {
		status := strings.ToLower(strings.TrimSpace(run.Status))
		conclusion := strings.ToLower(strings.TrimSpace(run.Conclusion))

		switch status {
		case "queued", "in_progress", "waiting", "requested", "pending":
			hasPending = true
		case "completed":
			switch conclusion {
			case "success", "neutral", "skipped":
				// passing conclusion
			case "failure", "timed_out", "cancelled":
				hasFailed = true
			case "action_required", "startup_failure":
				hasError = true
			default:
				// Fail closed on empty or unrecognized completed conclusion.
				hasError = true
			}
		default:
			hasError = true
		}
	}

	switch {
	case hasFailed:
		return state.CIFailed
	case hasError:
		return state.CIError
	case hasPending:
		return state.CIPending
	default:
		return state.CIPassed
	}
}

func verifyPublishApproval(task state.Task, reqDiffSHA, reqHeadSHA string) (state.ApprovalID, error) {
	if !task.HasValidPublishApproval() {
		return "", fmt.Errorf("%w: task %s/%s has no valid human publish approval",
			ErrPublishNotApproved, task.ProjectID, task.ID)
	}
	if task.DiffSHA == "" || task.DiffSHA != reqDiffSHA {
		return "", fmt.Errorf("%w: request diff_sha does not match task approved diff_sha", ErrPublishNotApproved)
	}
	if task.HeadSHA == "" || task.HeadSHA != reqHeadSHA {
		return "", fmt.Errorf("%w: request head_sha does not match task approved head_sha", ErrPublishNotApproved)
	}

	for i := len(task.Approvals) - 1; i >= 0; i-- {
		app := task.Approvals[i]
		if app.Scope != state.ApprovalScopePublish {
			continue
		}
		if app.ActorType != state.ActorHuman ||
			app.Decision != state.DecisionApproved ||
			app.BoundDiffSHA != reqDiffSHA ||
			app.BoundHeadSHA != reqHeadSHA {
			return "", fmt.Errorf("%w: latest publish approval does not authorize exact SHAs", ErrPublishNotApproved)
		}
		return app.ID, nil
	}
	return "", fmt.Errorf("%w: missing publish approval record", ErrPublishNotApproved)
}

func resolvePublishAttempt(task state.Task, requested state.AttemptID) (state.Attempt, error) {
	if len(task.Attempts) == 0 {
		return state.Attempt{}, fmt.Errorf("%w: task %s/%s has no execution attempts", ErrInvalidRequest, task.ProjectID, task.ID)
	}
	if requested == "" {
		return task.Attempts[len(task.Attempts)-1], nil
	}
	for _, att := range task.Attempts {
		if att.ID == requested {
			return att, nil
		}
	}
	return state.Attempt{}, fmt.Errorf("%w: attempt %q not found on task %s/%s",
		ErrInvalidRequest, requested, task.ProjectID, task.ID)
}

func nextUniqueArtifactID(existing []state.Artifact, base string) state.ArtifactID {
	used := make(map[state.ArtifactID]bool, len(existing))
	for _, a := range existing {
		used[a.ID] = true
	}
	candidate := state.ArtifactID(base)
	if !used[candidate] {
		return candidate
	}
	for i := 2; ; i++ {
		next := state.ArtifactID(fmt.Sprintf("%s-%d", base, i))
		if !used[next] {
			return next
		}
	}
}
