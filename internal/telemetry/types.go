package telemetry

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/g-latam/fragua/internal/model"
)

// Fragua Phase 0 authorized external budget and quality thresholds (SMA-158).
const (
	Stage1CapUSD                 model.CostUSD = model.DefaultInitialHardCapUSD
	ReviewThresholdUSD           model.CostUSD = model.DefaultSoftWarningUSD
	Phase0CeilingUSD             model.CostUSD = model.Phase0CeilingUSD
	TargetMedianReviewMinutes    float64       = 30.0
	TargetActiveTimeReductionPct float64       = 25.0
	MaxCorrectionRounds          int           = 2
)

// Typed sentinel errors returned by telemetry validation, collection, and budget checks.
var (
	ErrInvalidTelemetry   = errors.New("telemetry: invalid telemetry data")
	ErrTaskNotFound       = errors.New("telemetry: task not found")
	ErrBudgetLimitReached = errors.New("telemetry: authorized budget limit reached")
)

// TaskCategory classifies benchmark and pilot tasks according to SMA-158 / SH0-04.
type TaskCategory string

const (
	CategoryBug       TaskCategory = "bug"
	CategoryFeature   TaskCategory = "feature"
	CategoryRefactor  TaskCategory = "refactor"
	CategoryAmbiguous TaskCategory = "ambiguous"
	CategoryBlocked   TaskCategory = "blocked"
)

// Valid reports whether c is a recognized task category.
func (c TaskCategory) Valid() bool {
	switch c {
	case CategoryBug, CategoryFeature, CategoryRefactor, CategoryAmbiguous, CategoryBlocked:
		return true
	default:
		return false
	}
}

// IsImplementable reports whether tasks of category c are expected to produce an accepted implementation.
func (c TaskCategory) IsImplementable() bool {
	switch c {
	case CategoryBug, CategoryFeature, CategoryRefactor:
		return true
	default:
		return false
	}
}

// IsSpecialCase reports whether tasks of category c are expected to be escalated rather than implemented.
func (c TaskCategory) IsSpecialCase() bool {
	return c == CategoryAmbiguous || c == CategoryBlocked
}

// BaselineSource declares whether a task's human baseline duration was measured directly or estimated.
type BaselineSource string

const (
	BaselineMeasured  BaselineSource = "measured"
	BaselineEstimated BaselineSource = "estimated"
)

// Valid reports whether s is a supported baseline provenance value.
func (s BaselineSource) Valid() bool {
	return s == BaselineMeasured || s == BaselineEstimated
}

// BudgetAlertLevel communicates the current Phase 0 external spending status.
type BudgetAlertLevel string

const (
	BudgetAlertOK                  BudgetAlertLevel = "ok"
	BudgetAlertStage1CapReached    BudgetAlertLevel = "stage1_cap_reached"
	BudgetAlertReviewThreshold     BudgetAlertLevel = "review_threshold_reached"
	BudgetAlertCeilingReached      BudgetAlertLevel = "ceiling_reached"
	BudgetAlertOverAuthorizedLimit BudgetAlertLevel = "over_authorized_limit"
)

// Valid reports whether l is a recognized budget alert level.
func (l BudgetAlertLevel) Valid() bool {
	switch l {
	case BudgetAlertOK,
		BudgetAlertStage1CapReached,
		BudgetAlertReviewThreshold,
		BudgetAlertCeilingReached,
		BudgetAlertOverAuthorizedLimit:
		return true
	default:
		return false
	}
}

// CostBreakdown separates fixed subscriptions, variable external costs (model APIs and CI/infra),
// human time, optional hourly valuation, and explicit hardware-purchase assumptions (SMA-158).
type CostBreakdown struct {
	SubscriptionUSD    model.CostUSD `json:"subscription_usd"`
	VariableModelUSD   model.CostUSD `json:"variable_model_usd"`
	VariableCIInfraUSD model.CostUSD `json:"variable_ci_infra_usd"`
	HumanActiveMinutes float64       `json:"human_active_minutes"`
	HumanReviewMinutes float64       `json:"human_review_minutes"`
	HumanHourlyRateUSD model.CostUSD `json:"human_hourly_rate_usd,omitempty"`
	HardwareAssumed    bool          `json:"hardware_assumed"`
}

// Validate rejects negative, NaN, or infinite values across all numeric cost fields.
func (c CostBreakdown) Validate() error {
	if err := validateNonNegativeFinite("subscription_usd", float64(c.SubscriptionUSD)); err != nil {
		return err
	}
	if err := validateNonNegativeFinite("variable_model_usd", float64(c.VariableModelUSD)); err != nil {
		return err
	}
	if err := validateNonNegativeFinite("variable_ci_infra_usd", float64(c.VariableCIInfraUSD)); err != nil {
		return err
	}
	if err := validateNonNegativeFinite("human_active_minutes", c.HumanActiveMinutes); err != nil {
		return err
	}
	if err := validateNonNegativeFinite("human_review_minutes", c.HumanReviewMinutes); err != nil {
		return err
	}
	if err := validateNonNegativeFinite("human_hourly_rate_usd", float64(c.HumanHourlyRateUSD)); err != nil {
		return err
	}
	return nil
}

// ExternalVariableUSD returns variable external spending (model APIs + CI/infra).
func (c CostBreakdown) ExternalVariableUSD() model.CostUSD {
	return c.VariableModelUSD + c.VariableCIInfraUSD
}

// DirectCostUSD returns total direct monetary spending (subscriptions + variable model + variable CI/infra).
func (c CostBreakdown) DirectCostUSD() model.CostUSD {
	return c.SubscriptionUSD + c.VariableModelUSD + c.VariableCIInfraUSD
}

// HumanLaborUSD returns optional monetized active human time when HumanHourlyRateUSD > 0.
func (c CostBreakdown) HumanLaborUSD() model.CostUSD {
	if c.HumanHourlyRateUSD <= 0 {
		return 0
	}
	return model.CostUSD((c.HumanActiveMinutes / 60.0) * float64(c.HumanHourlyRateUSD))
}

// ResourceSample captures local host/sandbox resource usage and optional explicitly-modeled power draw.
type ResourceSample struct {
	Timestamp      time.Time `json:"timestamp"`
	CPUPercent     float64   `json:"cpu_percent"`
	MemoryMiB      float64   `json:"memory_mib"`
	DiskMiB        float64   `json:"disk_mib"`
	DurationSec    float64   `json:"duration_sec"`
	EstimatedWatts float64   `json:"estimated_watts,omitempty"`
	EnergyMethod   string    `json:"energy_method,omitempty"`
}

// Validate rejects negative/NaN/Inf measurements and requires an explicit EnergyMethod whenever EstimatedWatts > 0.
func (s ResourceSample) Validate() error {
	if err := validateNonNegativeFinite("cpu_percent", s.CPUPercent); err != nil {
		return err
	}
	if err := validateNonNegativeFinite("memory_mib", s.MemoryMiB); err != nil {
		return err
	}
	if err := validateNonNegativeFinite("disk_mib", s.DiskMiB); err != nil {
		return err
	}
	if err := validateNonNegativeFinite("duration_sec", s.DurationSec); err != nil {
		return err
	}
	if err := validateNonNegativeFinite("estimated_watts", s.EstimatedWatts); err != nil {
		return err
	}
	if s.EstimatedWatts > 0 && strings.TrimSpace(s.EnergyMethod) == "" {
		return fmt.Errorf("%w: energy_method must be explicitly declared when estimated_watts > 0", ErrInvalidTelemetry)
	}
	return nil
}

// TaskRecord captures all attempts (including failed ones), model usage, strictly separated costs,
// host resource samples, and human baseline comparison data for a single task.
type TaskRecord struct {
	TaskID               string           `json:"task_id"`
	Category             TaskCategory     `json:"category"`
	Attempts             int              `json:"attempts"`
	FailedAttempts       int              `json:"failed_attempts"`
	Accepted             bool             `json:"accepted"`
	CorrectionRounds     int              `json:"correction_rounds"`
	EscalatedCorrectly   bool             `json:"escalated_correctly"`
	InputTokens          int              `json:"input_tokens"`
	OutputTokens         int              `json:"output_tokens"`
	ModelCalls           int              `json:"model_calls"`
	FailedModelCalls     int              `json:"failed_model_calls"`
	Costs                CostBreakdown    `json:"costs"`
	Resources            []ResourceSample `json:"resources,omitempty"`
	BaselineHumanMinutes float64          `json:"baseline_human_minutes"`
	BaselineSource       BaselineSource   `json:"baseline_source"`
}

// Validate enforces structural and numerical invariants on a TaskRecord.
func (r TaskRecord) Validate() error {
	if strings.TrimSpace(r.TaskID) == "" {
		return fmt.Errorf("%w: task_id must not be empty", ErrInvalidTelemetry)
	}
	if !r.Category.Valid() {
		return fmt.Errorf("%w: invalid category %q", ErrInvalidTelemetry, r.Category)
	}
	if r.Attempts < 0 {
		return fmt.Errorf("%w: attempts must be >= 0", ErrInvalidTelemetry)
	}
	if r.FailedAttempts < 0 {
		return fmt.Errorf("%w: failed_attempts must be >= 0", ErrInvalidTelemetry)
	}
	if r.FailedAttempts > r.Attempts {
		return fmt.Errorf("%w: failed_attempts (%d) exceeds attempts (%d)", ErrInvalidTelemetry, r.FailedAttempts, r.Attempts)
	}
	if r.CorrectionRounds < 0 {
		return fmt.Errorf("%w: correction_rounds must be >= 0", ErrInvalidTelemetry)
	}
	if r.InputTokens < 0 {
		return fmt.Errorf("%w: input_tokens must be >= 0", ErrInvalidTelemetry)
	}
	if r.OutputTokens < 0 {
		return fmt.Errorf("%w: output_tokens must be >= 0", ErrInvalidTelemetry)
	}
	if r.ModelCalls < 0 {
		return fmt.Errorf("%w: model_calls must be >= 0", ErrInvalidTelemetry)
	}
	if r.FailedModelCalls < 0 {
		return fmt.Errorf("%w: failed_model_calls must be >= 0", ErrInvalidTelemetry)
	}
	if r.FailedModelCalls > r.ModelCalls {
		return fmt.Errorf("%w: failed_model_calls (%d) exceeds model_calls (%d)", ErrInvalidTelemetry, r.FailedModelCalls, r.ModelCalls)
	}
	if err := r.Costs.Validate(); err != nil {
		return fmt.Errorf("task %q costs: %w", r.TaskID, err)
	}
	for i, sample := range r.Resources {
		if err := sample.Validate(); err != nil {
			return fmt.Errorf("task %q resource[%d]: %w", r.TaskID, i, err)
		}
	}
	if err := validateNonNegativeFinite("baseline_human_minutes", r.BaselineHumanMinutes); err != nil {
		return err
	}
	if !r.BaselineSource.Valid() {
		return fmt.Errorf("%w: baseline_source must be %q or %q, got %q",
			ErrInvalidTelemetry, BaselineMeasured, BaselineEstimated, r.BaselineSource)
	}
	return nil
}

// clone returns a defensive copy of r with an independent Resources slice.
func (r TaskRecord) clone() TaskRecord {
	cp := r
	if len(r.Resources) > 0 {
		cp.Resources = make([]ResourceSample, len(r.Resources))
		copy(cp.Resources, r.Resources)
	}
	return cp
}

func validateNonNegativeFinite(field string, v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%w: %s must be finite", ErrInvalidTelemetry, field)
	}
	if v < 0 {
		return fmt.Errorf("%w: %s must be >= 0, got %v", ErrInvalidTelemetry, field, v)
	}
	return nil
}

func validatePositiveFinite(field string, v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%w: %s must be finite", ErrInvalidTelemetry, field)
	}
	if v <= 0 {
		return fmt.Errorf("%w: %s must be > 0, got %v", ErrInvalidTelemetry, field, v)
	}
	return nil
}
