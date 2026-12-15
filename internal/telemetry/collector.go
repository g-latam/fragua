package telemetry

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/g-latam/fragua/internal/model"
)

const (
	// SnapshotSchemaVersion identifies the durable JSON schema version written by Collector.SaveJSON.
	SnapshotSchemaVersion = 1

	// DefaultBillingCaveat documents the non-authoritative boundary between local telemetry and provider billing.
	DefaultBillingCaveat = "Local budget counters are operational estimates only; they do NOT guarantee an exact external billing cutoff and require reconciliation against provider invoices and console spend (with auto-recharge disabled)."
)

// BudgetPolicy configures Fragua's Phase 0 external variable spending alerts and active run limit.
type BudgetPolicy struct {
	Stage1CapUSD       model.CostUSD `json:"stage1_cap_usd"`
	ReviewThresholdUSD model.CostUSD `json:"review_threshold_usd"`
	CeilingUSD         model.CostUSD `json:"ceiling_usd"`
	AuthorizedLimitUSD model.CostUSD `json:"authorized_limit_usd"`
	PendingExternalUSD model.CostUSD `json:"pending_external_usd,omitempty"`
}

// DefaultStage1BudgetPolicy returns the Stage 1 authorized limit (USD 100) with Phase 0 alert milestones.
func DefaultStage1BudgetPolicy() BudgetPolicy {
	return BudgetPolicy{
		Stage1CapUSD:       Stage1CapUSD,
		ReviewThresholdUSD: ReviewThresholdUSD,
		CeilingUSD:         Phase0CeilingUSD,
		AuthorizedLimitUSD: Stage1CapUSD,
	}
}

// Phase0BenchmarkBudgetPolicy returns the Phase 0 benchmark policy (USD 250 review alert, USD 350 ceiling).
func Phase0BenchmarkBudgetPolicy() BudgetPolicy {
	return BudgetPolicy{
		Stage1CapUSD:       Stage1CapUSD,
		ReviewThresholdUSD: ReviewThresholdUSD,
		CeilingUSD:         Phase0CeilingUSD,
		AuthorizedLimitUSD: Phase0CeilingUSD,
	}
}

// Validate enforces finite positive thresholds, monotonic milestones, and AuthorizedLimitUSD <= CeilingUSD.
func (p BudgetPolicy) Validate() error {
	if err := validatePositiveFinite("stage1_cap_usd", float64(p.Stage1CapUSD)); err != nil {
		return err
	}
	if err := validatePositiveFinite("review_threshold_usd", float64(p.ReviewThresholdUSD)); err != nil {
		return err
	}
	if err := validatePositiveFinite("ceiling_usd", float64(p.CeilingUSD)); err != nil {
		return err
	}
	if err := validatePositiveFinite("authorized_limit_usd", float64(p.AuthorizedLimitUSD)); err != nil {
		return err
	}
	if err := validateNonNegativeFinite("pending_external_usd", float64(p.PendingExternalUSD)); err != nil {
		return err
	}
	if p.Stage1CapUSD > p.ReviewThresholdUSD {
		return fmt.Errorf("%w: stage1_cap_usd (%s) exceeds review_threshold_usd (%s)",
			ErrInvalidTelemetry, p.Stage1CapUSD, p.ReviewThresholdUSD)
	}
	if p.ReviewThresholdUSD > p.CeilingUSD {
		return fmt.Errorf("%w: review_threshold_usd (%s) exceeds ceiling_usd (%s)",
			ErrInvalidTelemetry, p.ReviewThresholdUSD, p.CeilingUSD)
	}
	if p.AuthorizedLimitUSD > p.CeilingUSD {
		return fmt.Errorf("%w: authorized_limit_usd (%s) exceeds ceiling_usd (%s)",
			ErrInvalidTelemetry, p.AuthorizedLimitUSD, p.CeilingUSD)
	}
	return nil
}

// BudgetStatus captures current external variable spend, pending charges, alert status, and cutoff caveats.
type BudgetStatus struct {
	VariableModelUSD       model.CostUSD    `json:"variable_model_usd"`
	VariableCIInfraUSD     model.CostUSD    `json:"variable_ci_infra_usd"`
	ExternalVariableUSD    model.CostUSD    `json:"external_variable_usd"`
	PendingExternalUSD     model.CostUSD    `json:"pending_external_usd"`
	EffectiveExternalUSD   model.CostUSD    `json:"effective_external_usd"`
	AuthorizedLimitUSD     model.CostUSD    `json:"authorized_limit_usd"`
	RemainingAuthorizedUSD model.CostUSD    `json:"remaining_authorized_usd"`
	AlertLevel             BudgetAlertLevel `json:"alert_level"`
	AllowNewRuns           bool             `json:"allow_new_runs"`
	ReviewRequired         bool             `json:"review_required"`
	BillingCaveat          string           `json:"billing_caveat"`
}

// CollectorSnapshot is the durable, deterministic JSON representation of a Collector.
type CollectorSnapshot struct {
	SchemaVersion      int           `json:"schema_version"`
	GeneratedAt        time.Time     `json:"generated_at"`
	PendingExternalUSD model.CostUSD `json:"pending_external_usd"`
	Tasks              []TaskRecord  `json:"tasks"`
}

// Collector is a thread-safe aggregator for task attempts, model/CI/human costs, and resource samples.
type Collector struct {
	mu                 sync.RWMutex
	tasks              map[string]*TaskRecord
	pendingExternalUSD model.CostUSD
	now                func() time.Time
}

// NewCollector constructs an empty, thread-safe Collector.
func NewCollector() *Collector {
	return &Collector{
		tasks: make(map[string]*TaskRecord),
		now:   time.Now,
	}
}

// UpsertTask validates and inserts or replaces a task record.
func (c *Collector) UpsertTask(record TaskRecord) error {
	if err := record.Validate(); err != nil {
		return err
	}
	cp := record.clone()

	c.mu.Lock()
	defer c.mu.Unlock()
	c.tasks[cp.TaskID] = &cp
	return nil
}

// RecordAttempt increments the task's attempt counters, tracking both successful and failed attempts.
func (c *Collector) RecordAttempt(taskID string, succeeded bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	rec, ok := c.tasks[taskID]
	if !ok {
		return fmt.Errorf("%w: %q", ErrTaskNotFound, taskID)
	}
	rec.Attempts++
	if !succeeded {
		rec.FailedAttempts++
	}
	return nil
}

// RecordModelCall records a single model call (successful or failed) and adds its tokens and USD cost.
func (c *Collector) RecordModelCall(taskID string, inputTokens, outputTokens int, costUSD model.CostUSD, succeeded bool) error {
	if inputTokens < 0 {
		return fmt.Errorf("%w: input_tokens must be >= 0", ErrInvalidTelemetry)
	}
	if outputTokens < 0 {
		return fmt.Errorf("%w: output_tokens must be >= 0", ErrInvalidTelemetry)
	}
	if err := validateNonNegativeFinite("cost_usd", float64(costUSD)); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	rec, ok := c.tasks[taskID]
	if !ok {
		return fmt.Errorf("%w: %q", ErrTaskNotFound, taskID)
	}
	rec.ModelCalls++
	if !succeeded {
		rec.FailedModelCalls++
	}
	rec.InputTokens += inputTokens
	rec.OutputTokens += outputTokens
	rec.Costs.VariableModelUSD += costUSD
	return nil
}

// IngestModelLedger accumulates a model.LedgerSnapshot (including failed calls and their costs) into taskID.
func (c *Collector) IngestModelLedger(taskID string, snap model.LedgerSnapshot) error {
	if snap.TotalCalls < 0 || snap.FailedCalls < 0 || snap.SuccessfulCalls < 0 {
		return fmt.Errorf("%w: ledger call counts must be >= 0", ErrInvalidTelemetry)
	}
	if snap.FailedCalls > snap.TotalCalls {
		return fmt.Errorf("%w: ledger failed_calls (%d) exceeds total_calls (%d)",
			ErrInvalidTelemetry, snap.FailedCalls, snap.TotalCalls)
	}
	if snap.TotalInputTokens < 0 || snap.TotalOutputTokens < 0 {
		return fmt.Errorf("%w: ledger token counts must be >= 0", ErrInvalidTelemetry)
	}
	if err := validateNonNegativeFinite("ledger total_cost_usd", float64(snap.TotalCostUSD)); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	rec, ok := c.tasks[taskID]
	if !ok {
		return fmt.Errorf("%w: %q", ErrTaskNotFound, taskID)
	}
	rec.ModelCalls += snap.TotalCalls
	rec.FailedModelCalls += snap.FailedCalls
	rec.InputTokens += snap.TotalInputTokens
	rec.OutputTokens += snap.TotalOutputTokens
	rec.Costs.VariableModelUSD += snap.TotalCostUSD
	return nil
}

// RecordCIInfraCost adds variable external CI/infrastructure charges to taskID.
func (c *Collector) RecordCIInfraCost(taskID string, costUSD model.CostUSD) error {
	if err := validateNonNegativeFinite("variable_ci_infra_usd", float64(costUSD)); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	rec, ok := c.tasks[taskID]
	if !ok {
		return fmt.Errorf("%w: %q", ErrTaskNotFound, taskID)
	}
	rec.Costs.VariableCIInfraUSD += costUSD
	return nil
}

// RecordSubscriptionCost adds fixed subscription cost attributed to taskID.
func (c *Collector) RecordSubscriptionCost(taskID string, costUSD model.CostUSD) error {
	if err := validateNonNegativeFinite("subscription_usd", float64(costUSD)); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	rec, ok := c.tasks[taskID]
	if !ok {
		return fmt.Errorf("%w: %q", ErrTaskNotFound, taskID)
	}
	rec.Costs.SubscriptionUSD += costUSD
	return nil
}

// RecordHumanTime adds active and review minutes (and optional hourly rate when > 0) to taskID.
func (c *Collector) RecordHumanTime(taskID string, activeMinutes, reviewMinutes float64, hourlyRateUSD model.CostUSD) error {
	if err := validateNonNegativeFinite("human_active_minutes", activeMinutes); err != nil {
		return err
	}
	if err := validateNonNegativeFinite("human_review_minutes", reviewMinutes); err != nil {
		return err
	}
	if err := validateNonNegativeFinite("human_hourly_rate_usd", float64(hourlyRateUSD)); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	rec, ok := c.tasks[taskID]
	if !ok {
		return fmt.Errorf("%w: %q", ErrTaskNotFound, taskID)
	}
	rec.Costs.HumanActiveMinutes += activeMinutes
	rec.Costs.HumanReviewMinutes += reviewMinutes
	if hourlyRateUSD > 0 {
		rec.Costs.HumanHourlyRateUSD = hourlyRateUSD
	}
	return nil
}

// RecordResourceSample validates and appends a ResourceSample to taskID.
func (c *Collector) RecordResourceSample(taskID string, sample ResourceSample) error {
	if err := sample.Validate(); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	rec, ok := c.tasks[taskID]
	if !ok {
		return fmt.Errorf("%w: %q", ErrTaskNotFound, taskID)
	}
	rec.Resources = append(rec.Resources, sample)
	return nil
}

// SetTaskOutcome updates acceptance, correction rounds, and special-case escalation status for taskID.
func (c *Collector) SetTaskOutcome(taskID string, accepted bool, correctionRounds int, escalatedCorrectly bool) error {
	if correctionRounds < 0 {
		return fmt.Errorf("%w: correction_rounds must be >= 0", ErrInvalidTelemetry)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	rec, ok := c.tasks[taskID]
	if !ok {
		return fmt.Errorf("%w: %q", ErrTaskNotFound, taskID)
	}
	rec.Accepted = accepted
	rec.CorrectionRounds = correctionRounds
	rec.EscalatedCorrectly = escalatedCorrectly
	return nil
}

// SetPendingExternalUSD records known unsettled/in-flight external charges to factor into budget checks.
func (c *Collector) SetPendingExternalUSD(amount model.CostUSD) error {
	if err := validateNonNegativeFinite("pending_external_usd", float64(amount)); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pendingExternalUSD = amount
	return nil
}

// PendingExternalUSD returns the currently recorded pending external charges.
func (c *Collector) PendingExternalUSD() model.CostUSD {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.pendingExternalUSD
}

// GetTask returns a defensive copy of the task record for taskID.
func (c *Collector) GetTask(taskID string) (TaskRecord, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	rec, ok := c.tasks[taskID]
	if !ok {
		return TaskRecord{}, false
	}
	return rec.clone(), true
}

// Tasks returns defensive copies of all recorded tasks sorted deterministically by TaskID.
func (c *Collector) Tasks() []TaskRecord {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sortedTasksLocked()
}

func (c *Collector) sortedTasksLocked() []TaskRecord {
	ids := make([]string, 0, len(c.tasks))
	for id := range c.tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	out := make([]TaskRecord, 0, len(ids))
	for _, id := range ids {
		out = append(out, c.tasks[id].clone())
	}
	return out
}

// Snapshot builds a deterministic point-in-time CollectorSnapshot.
func (c *Collector) Snapshot() CollectorSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return CollectorSnapshot{
		SchemaVersion:      SnapshotSchemaVersion,
		GeneratedAt:        c.now().UTC(),
		PendingExternalUSD: c.pendingExternalUSD,
		Tasks:              c.sortedTasksLocked(),
	}
}

// SaveJSON persists a CollectorSnapshot atomically using a temporary file and rename in the same directory.
func (c *Collector) SaveJSON(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("%w: save path must not be empty", ErrInvalidTelemetry)
	}

	snap := c.Snapshot()
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("telemetry: marshal snapshot: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("telemetry: create directory %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".telemetry-*.tmp")
	if err != nil {
		return fmt.Errorf("telemetry: create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("telemetry: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("telemetry: sync temp file: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("telemetry: chmod temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("telemetry: close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("telemetry: atomic rename to %q: %w", path, err)
	}
	cleanup = false
	return nil
}

// LoadJSON reads and validates a persisted CollectorSnapshot from path into a new Collector.
func LoadJSON(path string) (*Collector, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("telemetry: read %q: %w", path, err)
	}

	var snap CollectorSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("%w: invalid json: %v", ErrInvalidTelemetry, err)
	}
	if err := validateNonNegativeFinite("pending_external_usd", float64(snap.PendingExternalUSD)); err != nil {
		return nil, err
	}

	c := NewCollector()
	c.pendingExternalUSD = snap.PendingExternalUSD

	for _, task := range snap.Tasks {
		if err := task.Validate(); err != nil {
			return nil, err
		}
		if _, exists := c.tasks[task.TaskID]; exists {
			return nil, fmt.Errorf("%w: duplicate task_id %q in snapshot", ErrInvalidTelemetry, task.TaskID)
		}
		cp := task.clone()
		c.tasks[cp.TaskID] = &cp
	}
	return c, nil
}

// EvaluateBudget evaluates external variable spending (model APIs + CI/infra + pending external charges)
// against policy. Fixed subscriptions are intentionally excluded from variable external budget caps.
func (c *Collector) EvaluateBudget(policy BudgetPolicy) (BudgetStatus, error) {
	if err := policy.Validate(); err != nil {
		return BudgetStatus{}, err
	}

	c.mu.RLock()
	var modelUSD, ciUSD model.CostUSD
	for _, rec := range c.tasks {
		modelUSD += rec.Costs.VariableModelUSD
		ciUSD += rec.Costs.VariableCIInfraUSD
	}
	pendingUSD := c.pendingExternalUSD + policy.PendingExternalUSD
	c.mu.RUnlock()

	externalVariable := modelUSD + ciUSD
	effectiveExternal := externalVariable + pendingUSD

	remaining := policy.AuthorizedLimitUSD - effectiveExternal
	if remaining < 0 {
		remaining = 0
	}

	alert := BudgetAlertOK
	switch {
	case effectiveExternal > policy.AuthorizedLimitUSD:
		alert = BudgetAlertOverAuthorizedLimit
	case effectiveExternal >= policy.CeilingUSD:
		alert = BudgetAlertCeilingReached
	case effectiveExternal >= policy.ReviewThresholdUSD:
		alert = BudgetAlertReviewThreshold
	case effectiveExternal >= policy.Stage1CapUSD:
		alert = BudgetAlertStage1CapReached
	}

	return BudgetStatus{
		VariableModelUSD:       modelUSD,
		VariableCIInfraUSD:     ciUSD,
		ExternalVariableUSD:    externalVariable,
		PendingExternalUSD:     pendingUSD,
		EffectiveExternalUSD:   effectiveExternal,
		AuthorizedLimitUSD:     policy.AuthorizedLimitUSD,
		RemainingAuthorizedUSD: remaining,
		AlertLevel:             alert,
		AllowNewRuns:           effectiveExternal < policy.AuthorizedLimitUSD,
		ReviewRequired:         effectiveExternal >= policy.ReviewThresholdUSD,
		BillingCaveat:          DefaultBillingCaveat,
	}, nil
}

// EstimateEnergyKWh computes total estimated energy (kWh) strictly from samples with an explicitly
// declared EnergyMethod. Samples without EnergyMethod (or with invalid values) are excluded and set partial=true.
func EstimateEnergyKWh(samples []ResourceSample) (kwh float64, declaredMethods []string, partial bool) {
	if len(samples) == 0 {
		return 0, nil, false
	}

	methodSet := make(map[string]struct{})
	for _, s := range samples {
		method := strings.TrimSpace(s.EnergyMethod)
		if method == "" {
			partial = true
			continue
		}
		if err := validateNonNegativeFinite("estimated_watts", s.EstimatedWatts); err != nil {
			partial = true
			continue
		}
		if err := validateNonNegativeFinite("duration_sec", s.DurationSec); err != nil {
			partial = true
			continue
		}
		kwh += (s.EstimatedWatts * s.DurationSec) / 3_600_000.0
		methodSet[method] = struct{}{}
	}

	if len(methodSet) > 0 {
		declaredMethods = make([]string, 0, len(methodSet))
		for m := range methodSet {
			declaredMethods = append(declaredMethods, m)
		}
		sort.Strings(declaredMethods)
	}
	return kwh, declaredMethods, partial
}
