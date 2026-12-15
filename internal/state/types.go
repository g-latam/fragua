package state

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
)

const maxIDLength = 128

// Sentinel errors returned across durable state validation, transitions, approvals, and persistence.
var (
	ErrInvalidID             = errors.New("state: invalid identifier")
	ErrInvalidStatus         = errors.New("state: invalid status")
	ErrInvalidTransition     = errors.New("state: invalid execution status transition")
	ErrUnresolvedUncertainOp = errors.New("state: unresolved uncertain operations prevent completion")
	ErrSelfApprovalForbidden = errors.New("state: non-human actor cannot approve")
	ErrInvalidApproval       = errors.New("state: invalid approval")
	ErrApprovalRequired      = errors.New("state: valid human approval required")
	ErrInvalidRecord         = errors.New("state: invalid record")
	ErrTaskNotFound          = errors.New("state: task not found")
	ErrTaskAlreadyExists     = errors.New("state: task already exists")
	ErrAttemptNotFound       = errors.New("state: attempt not found")
	ErrUncertainOpNotFound   = errors.New("state: uncertain operation not found")
	ErrDuplicateRecord       = errors.New("state: duplicate record")
)

// Strongly typed domain identifiers validated against path traversal, slashes, empty strings, and control chars.
type (
	ProjectID  string
	TaskID     string
	AttemptID  string
	ApprovalID string
	ArtifactID string
)

// Validate checks that id satisfies strict identifier and filesystem safety rules.
func (id ProjectID) Validate() error { return ValidateID(string(id)) }

// Validate checks that id satisfies strict identifier and filesystem safety rules.
func (id TaskID) Validate() error { return ValidateID(string(id)) }

// Validate checks that id satisfies strict identifier and filesystem safety rules.
func (id AttemptID) Validate() error { return ValidateID(string(id)) }

// Validate checks that id satisfies strict identifier and filesystem safety rules.
func (id ApprovalID) Validate() error { return ValidateID(string(id)) }

// Validate checks that id satisfies strict identifier and filesystem safety rules.
func (id ArtifactID) Validate() error { return ValidateID(string(id)) }

// ValidateID enforces a strict, fail-closed identifier grammar safe for local storage paths.
// It rejects empty values, whitespace, path traversal (".."), slashes, backslashes, control chars,
// leading dots/dashes, non-ASCII characters, and identifiers longer than 128 bytes.
func ValidateID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: must not be empty", ErrInvalidID)
	}
	if len(id) > maxIDLength {
		return fmt.Errorf("%w: length %d exceeds maximum %d", ErrInvalidID, len(id), maxIDLength)
	}
	if id == "." || id == ".." || strings.Contains(id, "..") {
		return fmt.Errorf("%w: path traversal sequence not allowed in %q", ErrInvalidID, id)
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		if b < 0x20 || b == 0x7f {
			return fmt.Errorf("%w: control character not allowed", ErrInvalidID)
		}
		if b == '/' || b == '\\' {
			return fmt.Errorf("%w: path separator not allowed in %q", ErrInvalidID, id)
		}
		isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if i == 0 && !isAlphaNum {
			return fmt.Errorf("%w: must start with ASCII alphanumeric in %q", ErrInvalidID, id)
		}
		if !isAlphaNum && b != '.' && b != '-' && b != '_' {
			return fmt.Errorf("%w: unsupported character %q in %q", ErrInvalidID, b, id)
		}
	}
	return nil
}

// ComputeSHA256 returns the lowercase hex-encoded SHA-256 digest of data.
func ComputeSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ExecutionStatus tracks local task execution lifecycle independently of CI and human acceptance.
type ExecutionStatus string

const (
	ExecutionQueued               ExecutionStatus = "queued"
	ExecutionPlanning             ExecutionStatus = "planning"
	ExecutionAwaitingPlanApproval ExecutionStatus = "awaiting_plan_approval"
	ExecutionRunning              ExecutionStatus = "running"
	ExecutionCompleted            ExecutionStatus = "completed"
	ExecutionFailed               ExecutionStatus = "failed"
	ExecutionInterrupted          ExecutionStatus = "interrupted"
	ExecutionUnknown              ExecutionStatus = "unknown"
	ExecutionStopped              ExecutionStatus = "stopped"
)

// Valid reports whether s is a recognized ExecutionStatus.
func (s ExecutionStatus) Valid() bool {
	switch s {
	case ExecutionQueued,
		ExecutionPlanning,
		ExecutionAwaitingPlanApproval,
		ExecutionRunning,
		ExecutionCompleted,
		ExecutionFailed,
		ExecutionInterrupted,
		ExecutionUnknown,
		ExecutionStopped:
		return true
	default:
		return false
	}
}

// CIStatus tracks external CI verification independently of local execution and human acceptance.
type CIStatus string

const (
	CINotRun  CIStatus = "not_run"
	CIPending CIStatus = "pending"
	CIPassed  CIStatus = "passed"
	CIFailed  CIStatus = "failed"
	CIError   CIStatus = "error"
)

// Valid reports whether s is a recognized CIStatus.
func (s CIStatus) Valid() bool {
	switch s {
	case CINotRun, CIPending, CIPassed, CIFailed, CIError:
		return true
	default:
		return false
	}
}

// AcceptanceStatus tracks human review/acceptance independently of execution and CI status.
type AcceptanceStatus string

const (
	AcceptancePending          AcceptanceStatus = "pending"
	AcceptanceChangesRequested AcceptanceStatus = "changes_requested"
	AcceptanceAccepted         AcceptanceStatus = "accepted"
	AcceptanceRejected         AcceptanceStatus = "rejected"
)

// Valid reports whether s is a recognized AcceptanceStatus.
func (s AcceptanceStatus) Valid() bool {
	switch s {
	case AcceptancePending, AcceptanceChangesRequested, AcceptanceAccepted, AcceptanceRejected:
		return true
	default:
		return false
	}
}

// executionTransitions defines the explicit finite state machine for ExecutionStatus.
// Key safety invariants:
//   - queued and planning CANNOT jump directly to running (must pass awaiting_plan_approval).
//   - interrupted and unknown CANNOT silently transition to completed (prevents false success).
//   - completed is terminal.
var executionTransitions = map[ExecutionStatus]map[ExecutionStatus]bool{
	ExecutionQueued: {
		ExecutionPlanning: true,
		ExecutionFailed:   true,
		ExecutionStopped:  true,
	},
	ExecutionPlanning: {
		ExecutionAwaitingPlanApproval: true,
		ExecutionFailed:               true,
		ExecutionInterrupted:          true,
		ExecutionUnknown:              true,
		ExecutionStopped:              true,
	},
	ExecutionAwaitingPlanApproval: {
		ExecutionRunning:  true,
		ExecutionPlanning: true,
		ExecutionFailed:   true,
		ExecutionStopped:  true,
	},
	ExecutionRunning: {
		ExecutionCompleted:   true,
		ExecutionFailed:      true,
		ExecutionInterrupted: true,
		ExecutionUnknown:     true,
		ExecutionStopped:     true,
	},
	ExecutionInterrupted: {
		ExecutionQueued:  true,
		ExecutionRunning: true,
		ExecutionFailed:  true,
		ExecutionStopped: true,
	},
	ExecutionUnknown: {
		ExecutionQueued:  true,
		ExecutionRunning: true,
		ExecutionFailed:  true,
		ExecutionStopped: true,
	},
	ExecutionFailed: {
		ExecutionQueued: true,
	},
	ExecutionStopped: {
		ExecutionQueued: true,
	},
	ExecutionCompleted: {},
}

// CanTransitionExecution reports whether moving from -> to is permitted by the execution FSM.
func CanTransitionExecution(from, to ExecutionStatus) bool {
	if !from.Valid() || !to.Valid() {
		return false
	}
	return executionTransitions[from][to]
}

// ValidateExecutionTransition validates both statuses and checks the explicit FSM transition table.
func ValidateExecutionTransition(from, to ExecutionStatus) error {
	if !from.Valid() {
		return fmt.Errorf("%w: unknown source execution status %q", ErrInvalidStatus, from)
	}
	if !to.Valid() {
		return fmt.Errorf("%w: unknown target execution status %q", ErrInvalidStatus, to)
	}
	if !CanTransitionExecution(from, to) {
		return fmt.Errorf("%w: %q -> %q is not allowed", ErrInvalidTransition, from, to)
	}
	return nil
}

// ApprovalScope identifies which gated action an approval authorizes.
type ApprovalScope string

const (
	ApprovalScopePlan    ApprovalScope = "plan"
	ApprovalScopePublish ApprovalScope = "publish"
)

// Valid reports whether s is a supported ApprovalScope.
func (s ApprovalScope) Valid() bool {
	return s == ApprovalScopePlan || s == ApprovalScopePublish
}

// ActorType classifies who issued an approval or action. Only ActorHuman may approve gated scopes.
type ActorType string

const (
	ActorHuman  ActorType = "human"
	ActorModel  ActorType = "model"
	ActorAgent  ActorType = "agent"
	ActorSystem ActorType = "system"
)

// ApprovalDecision records whether a gated review was approved or rejected.
type ApprovalDecision string

const (
	DecisionApproved ApprovalDecision = "approved"
	DecisionRejected ApprovalDecision = "rejected"
)

// Valid reports whether d is a supported ApprovalDecision.
func (d ApprovalDecision) Valid() bool {
	return d == DecisionApproved || d == DecisionRejected
}

// UncertainOutcome records reconciliation status for a side-effecting operation interrupted mid-flight.
type UncertainOutcome string

const (
	OutcomeUnknown             UncertainOutcome = "unknown"
	OutcomeConfirmedApplied    UncertainOutcome = "confirmed_applied"
	OutcomeConfirmedNotApplied UncertainOutcome = "confirmed_not_applied"
)

// Valid reports whether o is a supported UncertainOutcome.
func (o UncertainOutcome) Valid() bool {
	switch o {
	case OutcomeUnknown, OutcomeConfirmedApplied, OutcomeConfirmedNotApplied:
		return true
	default:
		return false
	}
}

// PlanRevision captures an immutable revision of a task execution plan.
type PlanRevision struct {
	Version     int       `json:"version"`
	Summary     string    `json:"summary"`
	ContentHash string    `json:"content_hash"`
	CreatedAt   time.Time `json:"created_at"`
}

// Validate checks structural invariants on a PlanRevision.
func (p PlanRevision) Validate() error {
	if p.Version <= 0 {
		return fmt.Errorf("%w: plan version must be > 0", ErrInvalidRecord)
	}
	if strings.TrimSpace(p.Summary) == "" {
		return fmt.Errorf("%w: plan summary must not be empty", ErrInvalidRecord)
	}
	if strings.TrimSpace(p.ContentHash) == "" {
		return fmt.Errorf("%w: plan content_hash must not be empty", ErrInvalidRecord)
	}
	return nil
}

// UncertainOperation tracks a side-effecting action whose completion could not be confirmed before interruption.
type UncertainOperation struct {
	ID         string           `json:"id"`
	Kind       string           `json:"kind"`
	Intent     string           `json:"intent"`
	StartedAt  time.Time        `json:"started_at"`
	Outcome    UncertainOutcome `json:"outcome"`
	Notes      string           `json:"notes,omitempty"`
	ResolvedAt *time.Time       `json:"resolved_at,omitempty"`
}

// Validate checks structural invariants on an UncertainOperation.
func (u UncertainOperation) Validate() error {
	if err := ValidateID(u.ID); err != nil {
		return fmt.Errorf("%w: uncertain operation id: %v", ErrInvalidRecord, err)
	}
	if strings.TrimSpace(u.Kind) == "" {
		return fmt.Errorf("%w: uncertain operation kind must not be empty", ErrInvalidRecord)
	}
	if strings.TrimSpace(u.Intent) == "" {
		return fmt.Errorf("%w: uncertain operation intent must not be empty", ErrInvalidRecord)
	}
	if !u.Outcome.Valid() {
		return fmt.Errorf("%w: invalid uncertain operation outcome %q", ErrInvalidRecord, u.Outcome)
	}
	return nil
}

// Attempt records one bounded execution attempt of a task against a specific approved plan revision.
type Attempt struct {
	ID              AttemptID            `json:"id"`
	Number          int                  `json:"number"`
	ExecutionStatus ExecutionStatus      `json:"execution_status"`
	CIStatus        CIStatus             `json:"ci_status"`
	BaseSHA         string               `json:"base_sha,omitempty"`
	DiffSHA         string               `json:"diff_sha,omitempty"`
	HeadSHA         string               `json:"head_sha,omitempty"`
	PlanVersion     int                  `json:"plan_version,omitempty"`
	PlanHash        string               `json:"plan_hash,omitempty"`
	StartedAt       time.Time            `json:"started_at"`
	FinishedAt      *time.Time           `json:"finished_at,omitempty"`
	UncertainOps    []UncertainOperation `json:"uncertain_ops,omitempty"`
}

// HasUnresolvedUncertainOps reports whether any uncertain operation on the attempt is still unknown.
func (a Attempt) HasUnresolvedUncertainOps() bool {
	for _, op := range a.UncertainOps {
		if op.Outcome == OutcomeUnknown {
			return true
		}
	}
	return false
}

// Approval records an explicit human decision bound to a plan revision or publish SHA state.
type Approval struct {
	ID           ApprovalID       `json:"id"`
	Scope        ApprovalScope    `json:"scope"`
	Approver     string           `json:"approver"`
	ActorType    ActorType        `json:"actor_type"`
	PlanVersion  int              `json:"plan_version,omitempty"`
	PlanHash     string           `json:"plan_hash,omitempty"`
	TargetSHA    string           `json:"target_sha,omitempty"`
	BoundDiffSHA string           `json:"bound_diff_sha,omitempty"`
	BoundHeadSHA string           `json:"bound_head_sha,omitempty"`
	Decision     ApprovalDecision `json:"decision"`
	Reason       string           `json:"reason,omitempty"`
	CreatedAt    time.Time        `json:"created_at"`
}

// Validate verifies structural invariants and strictly enforces human-only approval authority.
func (a Approval) Validate() error {
	if a.ActorType != ActorHuman {
		return fmt.Errorf("%w: actor_type %q is forbidden from issuing approvals", ErrSelfApprovalForbidden, a.ActorType)
	}
	if err := a.ID.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidApproval, err)
	}
	if !a.Scope.Valid() {
		return fmt.Errorf("%w: unsupported scope %q", ErrInvalidApproval, a.Scope)
	}
	if strings.TrimSpace(a.Approver) == "" {
		return fmt.Errorf("%w: approver must not be empty", ErrInvalidApproval)
	}
	if !a.Decision.Valid() {
		return fmt.Errorf("%w: unsupported decision %q", ErrInvalidApproval, a.Decision)
	}
	switch a.Scope {
	case ApprovalScopePlan:
		if a.PlanVersion <= 0 {
			return fmt.Errorf("%w: plan approval requires plan_version > 0", ErrInvalidApproval)
		}
		if strings.TrimSpace(a.PlanHash) == "" {
			return fmt.Errorf("%w: plan approval requires non-empty plan_hash", ErrInvalidApproval)
		}
	case ApprovalScopePublish:
		if strings.TrimSpace(a.TargetSHA) == "" {
			return fmt.Errorf("%w: publish approval requires non-empty target_sha", ErrInvalidApproval)
		}
	}
	return nil
}

// Artifact records a durable, content-addressed file attached to a task (diffs, logs, evidence).
type Artifact struct {
	ID        ArtifactID `json:"id"`
	Kind      string     `json:"kind"`
	Path      string     `json:"path"`
	SHA256    string     `json:"sha256"`
	SizeBytes int64      `json:"size_bytes"`
	Redacted  bool       `json:"redacted"`
	CreatedAt time.Time  `json:"created_at"`
}

// Validate verifies identifier safety, relative path containment, SHA-256 format, and non-negative size.
func (a Artifact) Validate() error {
	if err := a.ID.Validate(); err != nil {
		return fmt.Errorf("%w: artifact id: %v", ErrInvalidRecord, err)
	}
	if strings.TrimSpace(a.Kind) == "" {
		return fmt.Errorf("%w: artifact kind must not be empty", ErrInvalidRecord)
	}
	if err := validateRelativeArtifactPath(a.Path); err != nil {
		return err
	}
	if !isValidSHA256Hex(a.SHA256) {
		return fmt.Errorf("%w: artifact sha256 must be 64 hex characters", ErrInvalidRecord)
	}
	if a.SizeBytes < 0 {
		return fmt.Errorf("%w: artifact size_bytes must be >= 0", ErrInvalidRecord)
	}
	return nil
}

func validateRelativeArtifactPath(p string) error {
	if strings.TrimSpace(p) == "" {
		return fmt.Errorf("%w: artifact path must not be empty", ErrInvalidRecord)
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return fmt.Errorf("%w: artifact path contains control character", ErrInvalidRecord)
		}
		if p[i] == '\\' {
			return fmt.Errorf("%w: artifact path must use forward slashes", ErrInvalidRecord)
		}
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("%w: artifact path must be relative: %q", ErrInvalidRecord, p)
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(p, "..") {
		return fmt.Errorf("%w: artifact path traversal not allowed: %q", ErrInvalidRecord, p)
	}
	return nil
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

// AuditEvent is an append-only per-project ledger entry persisted to events.jsonl.
type AuditEvent struct {
	Seq       uint64         `json:"seq"`
	Timestamp time.Time      `json:"timestamp"`
	ProjectID ProjectID      `json:"project_id"`
	TaskID    TaskID         `json:"task_id,omitempty"`
	Type      string         `json:"type"`
	Actor     string         `json:"actor"`
	Payload   map[string]any `json:"payload,omitempty"`
}

// Task is the durable local source of truth for a single work item inside a project.
type Task struct {
	ID                 TaskID           `json:"id"`
	ProjectID          ProjectID        `json:"project_id"`
	Title              string           `json:"title"`
	Description        string           `json:"description,omitempty"`
	ExecutionStatus    ExecutionStatus  `json:"execution_status"`
	CIStatus           CIStatus         `json:"ci_status"`
	AcceptanceStatus   AcceptanceStatus `json:"acceptance_status"`
	BaseSHA            string           `json:"base_sha,omitempty"`
	DiffSHA            string           `json:"diff_sha,omitempty"`
	HeadSHA            string           `json:"head_sha,omitempty"`
	CurrentPlanVersion int              `json:"current_plan_version"`
	Plans              []PlanRevision   `json:"plans,omitempty"`
	Approvals          []Approval       `json:"approvals,omitempty"`
	Attempts           []Attempt        `json:"attempts,omitempty"`
	Artifacts          []Artifact       `json:"artifacts,omitempty"`
	CreatedAt          time.Time        `json:"created_at"`
	UpdatedAt          time.Time        `json:"updated_at"`
}

// CurrentPlan returns the latest recorded PlanRevision if one exists.
func (t Task) CurrentPlan() (PlanRevision, bool) {
	if t.CurrentPlanVersion <= 0 {
		return PlanRevision{}, false
	}
	for i := len(t.Plans) - 1; i >= 0; i-- {
		if t.Plans[i].Version == t.CurrentPlanVersion {
			return t.Plans[i], true
		}
	}
	return PlanRevision{}, false
}

// HasValidPlanApproval reports whether the latest plan approval is a human approval
// matching the current plan revision's version and content hash.
func (t Task) HasValidPlanApproval() bool {
	plan, ok := t.CurrentPlan()
	if !ok {
		return false
	}
	for i := len(t.Approvals) - 1; i >= 0; i-- {
		app := t.Approvals[i]
		if app.Scope != ApprovalScopePlan {
			continue
		}
		return app.ActorType == ActorHuman &&
			app.Decision == DecisionApproved &&
			app.PlanVersion == plan.Version &&
			app.PlanHash == plan.ContentHash
	}
	return false
}

// HasValidPublishApproval reports whether the latest publish approval is a human approval
// still bound to the task's exact current DiffSHA and HeadSHA.
func (t Task) HasValidPublishApproval() bool {
	if t.DiffSHA == "" && t.HeadSHA == "" {
		return false
	}
	for i := len(t.Approvals) - 1; i >= 0; i-- {
		app := t.Approvals[i]
		if app.Scope != ApprovalScopePublish {
			continue
		}
		if app.ActorType != ActorHuman || app.Decision != DecisionApproved || app.TargetSHA == "" {
			return false
		}
		if app.BoundDiffSHA != t.DiffSHA || app.BoundHeadSHA != t.HeadSHA {
			return false
		}
		return app.TargetSHA == t.HeadSHA || app.TargetSHA == t.DiffSHA
	}
	return false
}
