package telemetry

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/g-latam/fragua/internal/model"
)

// ReportOptions controls report generation, budget evaluation policy, and completeness disclosures.
type ReportOptions struct {
	BenchmarkComplete             bool
	BudgetPolicy                  BudgetPolicy
	ReconciledWithProviderInvoice bool
	GeneratedAt                   time.Time
}

// EconomyReport summarizes strictly separated costs, all attempts (including failures),
// SMA-158 quality/economy thresholds, host resources, budget status, and mandatory disclosures.
type EconomyReport struct {
	GeneratedAt       time.Time `json:"generated_at"`
	BenchmarkComplete bool      `json:"benchmark_complete"`
	PartialData       bool      `json:"partial_data"`

	// Task and attempt totals (failed attempts included explicitly).
	TotalTasks                     int `json:"total_tasks"`
	ImplementableTasks             int `json:"implementable_tasks"`
	SpecialCaseTasks               int `json:"special_case_tasks"`
	AcceptedTasks                  int `json:"accepted_tasks"`
	AcceptedWithinCorrectionLimit  int `json:"accepted_within_correction_limit"`
	SpecialCasesEscalatedCorrectly int `json:"special_cases_escalated_correctly"`
	TotalAttempts                  int `json:"total_attempts"`
	FailedAttempts                 int `json:"failed_attempts"`
	TotalModelCalls                int `json:"total_model_calls"`
	FailedModelCalls               int `json:"failed_model_calls"`
	TotalInputTokens               int `json:"total_input_tokens"`
	TotalOutputTokens              int `json:"total_output_tokens"`

	// Strictly separated cost totals.
	SubscriptionUSD           model.CostUSD `json:"subscription_usd"`
	VariableModelUSD          model.CostUSD `json:"variable_model_usd"`
	VariableCIInfraUSD        model.CostUSD `json:"variable_ci_infra_usd"`
	TotalExternalVariableUSD  model.CostUSD `json:"total_external_variable_usd"`
	TotalDirectCostUSD        model.CostUSD `json:"total_direct_cost_usd"`
	HardwareAssumed           bool          `json:"hardware_assumed"`
	TotalHumanActiveMinutes   float64       `json:"total_human_active_minutes"`
	TotalHumanReviewMinutes   float64       `json:"total_human_review_minutes"`
	TotalBaselineHumanMinutes float64       `json:"total_baseline_human_minutes"`
	HasHumanHourlyRate        bool          `json:"has_human_hourly_rate"`
	HumanLaborCostUSD         model.CostUSD `json:"human_labor_cost_usd,omitempty"`

	// Core SMA-158 economy and quality KPIs.
	CostPerAcceptedTaskUSD             model.CostUSD `json:"cost_per_accepted_task_usd"`
	ExternalVariablePerAcceptedTaskUSD model.CostUSD `json:"external_variable_per_accepted_task_usd"`
	CostPerAcceptedTaskAvailable       bool          `json:"cost_per_accepted_task_available"`
	MedianReviewMinutes                float64       `json:"median_review_minutes"`
	MedianReviewAvailable              bool          `json:"median_review_available"`
	MeetsMedianReviewThreshold         bool          `json:"meets_median_review_threshold"`
	ActiveHumanTimeReductionPct        float64       `json:"active_human_time_reduction_pct"`
	ActiveTimeReductionAvailable       bool          `json:"active_time_reduction_available"`
	MeetsActiveTimeReductionThreshold  bool          `json:"meets_active_time_reduction_threshold"`
	HasEstimatedBaselines              bool          `json:"has_estimated_baselines"`
	EstimatedBaselineCount             int           `json:"estimated_baseline_count"`

	// Host resource and declared energy estimates.
	ResourceSampleCount    int      `json:"resource_sample_count"`
	MaxCPUPercent          float64  `json:"max_cpu_percent"`
	MaxMemoryMiB           float64  `json:"max_memory_mib"`
	MaxDiskMiB             float64  `json:"max_disk_mib"`
	TotalSampleDurationSec float64  `json:"total_sample_duration_sec"`
	EstimatedEnergyKWh     float64  `json:"estimated_energy_kwh"`
	EnergyMethods          []string `json:"energy_methods,omitempty"`
	EnergyEstimatePartial  bool     `json:"energy_estimate_partial"`

	// Budget status and mandatory transparency disclosures.
	Budget      BudgetStatus `json:"budget"`
	Disclosures []string     `json:"disclosures"`
}

// BuildReport constructs an EconomyReport from collector with explicit cost separation,
// threshold checks (SMA-158), NaN/Inf-safe KPI calculations, and mandatory disclosures.
func BuildReport(collector *Collector, opts ReportOptions) (EconomyReport, error) {
	if collector == nil {
		return EconomyReport{}, fmt.Errorf("%w: collector must not be nil", ErrInvalidTelemetry)
	}

	policy := opts.BudgetPolicy
	if policy == (BudgetPolicy{}) {
		policy = DefaultStage1BudgetPolicy()
	}
	budgetStatus, err := collector.EvaluateBudget(policy)
	if err != nil {
		return EconomyReport{}, err
	}

	generatedAt := opts.GeneratedAt.UTC()
	if generatedAt.IsZero() {
		generatedAt = time.Now().UTC()
	}

	tasks := collector.Tasks()

	rep := EconomyReport{
		GeneratedAt:       generatedAt,
		BenchmarkComplete: opts.BenchmarkComplete,
		TotalTasks:        len(tasks),
		Budget:            budgetStatus,
	}

	reviewMinutes := make([]float64, 0, len(tasks))
	var allSamples []ResourceSample

	for _, t := range tasks {
		if t.Category.IsImplementable() {
			rep.ImplementableTasks++
			if t.Accepted && t.CorrectionRounds <= MaxCorrectionRounds {
				rep.AcceptedWithinCorrectionLimit++
			}
		} else if t.Category.IsSpecialCase() {
			rep.SpecialCaseTasks++
			if t.EscalatedCorrectly {
				rep.SpecialCasesEscalatedCorrectly++
			}
		}
		if t.Accepted {
			rep.AcceptedTasks++
		}

		rep.TotalAttempts += t.Attempts
		rep.FailedAttempts += t.FailedAttempts
		rep.TotalModelCalls += t.ModelCalls
		rep.FailedModelCalls += t.FailedModelCalls
		rep.TotalInputTokens += t.InputTokens
		rep.TotalOutputTokens += t.OutputTokens

		rep.SubscriptionUSD += t.Costs.SubscriptionUSD
		rep.VariableModelUSD += t.Costs.VariableModelUSD
		rep.VariableCIInfraUSD += t.Costs.VariableCIInfraUSD
		if t.Costs.HardwareAssumed {
			rep.HardwareAssumed = true
		}

		rep.TotalHumanActiveMinutes += t.Costs.HumanActiveMinutes
		rep.TotalHumanReviewMinutes += t.Costs.HumanReviewMinutes
		rep.TotalBaselineHumanMinutes += t.BaselineHumanMinutes
		if t.Costs.HumanHourlyRateUSD > 0 {
			rep.HasHumanHourlyRate = true
			rep.HumanLaborCostUSD += t.Costs.HumanLaborUSD()
		}

		if t.BaselineSource == BaselineEstimated {
			rep.HasEstimatedBaselines = true
			rep.EstimatedBaselineCount++
		}

		reviewMinutes = append(reviewMinutes, t.Costs.HumanReviewMinutes)

		for _, s := range t.Resources {
			allSamples = append(allSamples, s)
			if s.CPUPercent > rep.MaxCPUPercent {
				rep.MaxCPUPercent = s.CPUPercent
			}
			if s.MemoryMiB > rep.MaxMemoryMiB {
				rep.MaxMemoryMiB = s.MemoryMiB
			}
			if s.DiskMiB > rep.MaxDiskMiB {
				rep.MaxDiskMiB = s.DiskMiB
			}
			rep.TotalSampleDurationSec += s.DurationSec
		}
	}

	rep.TotalExternalVariableUSD = rep.VariableModelUSD + rep.VariableCIInfraUSD
	rep.TotalDirectCostUSD = rep.SubscriptionUSD + rep.TotalExternalVariableUSD
	rep.ResourceSampleCount = len(allSamples)

	rep.EstimatedEnergyKWh, rep.EnergyMethods, rep.EnergyEstimatePartial = EstimateEnergyKWh(allSamples)

	if rep.AcceptedTasks > 0 {
		rep.CostPerAcceptedTaskAvailable = true
		rep.CostPerAcceptedTaskUSD = rep.TotalDirectCostUSD / model.CostUSD(rep.AcceptedTasks)
		rep.ExternalVariablePerAcceptedTaskUSD = rep.TotalExternalVariableUSD / model.CostUSD(rep.AcceptedTasks)
	}

	if len(reviewMinutes) > 0 {
		rep.MedianReviewAvailable = true
		rep.MedianReviewMinutes = exactMedian(reviewMinutes)
		rep.MeetsMedianReviewThreshold = rep.MedianReviewMinutes <= TargetMedianReviewMinutes
	}

	if rep.TotalBaselineHumanMinutes > 0 {
		rep.ActiveTimeReductionAvailable = true
		rep.ActiveHumanTimeReductionPct = ((rep.TotalBaselineHumanMinutes - rep.TotalHumanActiveMinutes) / rep.TotalBaselineHumanMinutes) * 100.0
		rep.MeetsActiveTimeReductionThreshold = rep.ActiveHumanTimeReductionPct >= TargetActiveTimeReductionPct
	}

	if !opts.BenchmarkComplete ||
		rep.TotalTasks == 0 ||
		!rep.CostPerAcceptedTaskAvailable ||
		!rep.ActiveTimeReductionAvailable ||
		rep.EnergyEstimatePartial {
		rep.PartialData = true
	}

	rep.Disclosures = buildDisclosures(rep, opts)
	return rep, nil
}

func exactMedian(values []float64) float64 {
	sorted := make([]float64, len(values))
	copy(sorted, values)
	sort.Float64s(sorted)
	n := len(sorted)
	mid := n / 2
	if n%2 == 1 {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2.0
}

func buildDisclosures(rep EconomyReport, opts ReportOptions) []string {
	var d []string

	if !opts.BenchmarkComplete {
		d = append(d, "Pre-benchmark / partial data: SH0-16 early instrumentation is active before SH0-15 benchmark completion; final SH0-16 closure requires completed benchmark execution and invoice reconciliation.")
	} else if rep.PartialData {
		d = append(d, "Partial data: one or more economy or energy metrics could not be fully computed from the recorded dataset.")
	}

	if !rep.CostPerAcceptedTaskAvailable {
		d = append(d, "Cost per accepted task is unavailable because 0 accepted tasks have been recorded; all recorded attempt costs (including failed attempts) remain included in totals.")
	}

	if !rep.ActiveTimeReductionAvailable {
		d = append(d, "Active human time reduction percentage is unavailable because total baseline human minutes is 0.")
	}

	if rep.HasEstimatedBaselines {
		d = append(d, fmt.Sprintf("Estimated baseline disclosure: %d of %d task(s) use an 'estimated' human baseline instead of a directly 'measured' baseline.",
			rep.EstimatedBaselineCount, rep.TotalTasks))
	}

	if rep.HardwareAssumed {
		d = append(d, "Hardware assumption disclosure: at least one task record flagged hardware_assumed=true, deviating from the SMA-158 default of excluding hardware purchases.")
	} else {
		d = append(d, "Hardware assumption disclosure: no hardware purchase cost is assumed (hardware_assumed=false per SMA-158).")
	}

	if len(rep.EnergyMethods) > 0 {
		msg := fmt.Sprintf("Energy estimate disclosure: %.6f kWh computed strictly from declared method(s): %s.",
			rep.EstimatedEnergyKWh, strings.Join(rep.EnergyMethods, ", "))
		if rep.EnergyEstimatePartial {
			msg += " Estimate is partial because some resource samples did not declare an energy_method."
		}
		d = append(d, msg)
	} else if rep.EnergyEstimatePartial {
		d = append(d, "Energy estimate disclosure: resource samples lacked a declared energy_method; energy consumption was not silently estimated.")
	}

	d = append(d, rep.Budget.BillingCaveat)
	if !opts.ReconciledWithProviderInvoice {
		d = append(d, "Invoice reconciliation pending: recorded external variable costs have not yet been reconciled against provider invoices.")
	}

	return d
}

// MarshalJSON encodes EconomyReport as deterministic, indented JSON.
func MarshalJSON(report EconomyReport) ([]byte, error) {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("telemetry: marshal economy report: %w", err)
	}
	return append(data, '\n'), nil
}

// RenderMarkdown formats EconomyReport into a concise, redacted, human-reviewable Markdown report.
func RenderMarkdown(report EconomyReport) string {
	var b strings.Builder

	statusLabel := "Complete"
	if !report.BenchmarkComplete {
		statusLabel = "Pre-benchmark / Partial"
	} else if report.PartialData {
		statusLabel = "Partial"
	}

	fmt.Fprintf(&b, "# Fragua Economy & Telemetry Report\n\n")
	fmt.Fprintf(&b, "- **Generated at**: %s\n", report.GeneratedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- **Status**: %s (`partial_data=%t`, `benchmark_complete=%t`)\n", statusLabel, report.PartialData, report.BenchmarkComplete)
	fmt.Fprintf(&b, "- **Tasks**: %d total (%d implementable, %d special cases, %d accepted)\n",
		report.TotalTasks, report.ImplementableTasks, report.SpecialCaseTasks, report.AcceptedTasks)
	fmt.Fprintf(&b, "- **Attempts**: %d total (%d failed attempts explicitly included)\n", report.TotalAttempts, report.FailedAttempts)
	fmt.Fprintf(&b, "- **Model calls**: %d total (%d failed) | Tokens: %d in / %d out\n\n",
		report.TotalModelCalls, report.FailedModelCalls, report.TotalInputTokens, report.TotalOutputTokens)

	fmt.Fprintf(&b, "## Cost Separation\n\n")
	fmt.Fprintf(&b, "| Category | Value |\n")
	fmt.Fprintf(&b, "| --- | --- |\n")
	fmt.Fprintf(&b, "| Variable Model API (external) | %s |\n", report.VariableModelUSD)
	fmt.Fprintf(&b, "| Variable CI / Infra (external) | %s |\n", report.VariableCIInfraUSD)
	fmt.Fprintf(&b, "| Total External Variable | %s |\n", report.TotalExternalVariableUSD)
	fmt.Fprintf(&b, "| Fixed Subscriptions | %s |\n", report.SubscriptionUSD)
	fmt.Fprintf(&b, "| Total Direct Monetary Cost | %s |\n", report.TotalDirectCostUSD)
	fmt.Fprintf(&b, "| Human Active Time | %.2f min |\n", report.TotalHumanActiveMinutes)
	fmt.Fprintf(&b, "| Human Review Time | %.2f min |\n", report.TotalHumanReviewMinutes)
	if report.HasHumanHourlyRate {
		fmt.Fprintf(&b, "| Human Labor Valuation (optional rate) | %s |\n", report.HumanLaborCostUSD)
	}
	fmt.Fprintf(&b, "| Hardware Purchase Assumed | %t |\n\n", report.HardwareAssumed)

	fmt.Fprintf(&b, "## Economy & Quality KPIs (SMA-158)\n\n")
	if report.CostPerAcceptedTaskAvailable {
		fmt.Fprintf(&b, "- **Cost per accepted task (all attempts + subscriptions)**: %s (external variable only: %s)\n",
			report.CostPerAcceptedTaskUSD, report.ExternalVariablePerAcceptedTaskUSD)
	} else {
		fmt.Fprintf(&b, "- **Cost per accepted task**: N/A (0 accepted tasks)\n")
	}

	if report.MedianReviewAvailable {
		fmt.Fprintf(&b, "- **Median human review time**: %.2f min (threshold <= %.0f min: %s)\n",
			report.MedianReviewMinutes, TargetMedianReviewMinutes, passFailLabel(report.MeetsMedianReviewThreshold))
	} else {
		fmt.Fprintf(&b, "- **Median human review time**: N/A (0 tasks)\n")
	}

	if report.ActiveTimeReductionAvailable {
		fmt.Fprintf(&b, "- **Active human time reduction vs baseline**: %.2f%% (threshold >= %.0f%%: %s)\n",
			report.ActiveHumanTimeReductionPct, TargetActiveTimeReductionPct, passFailLabel(report.MeetsActiveTimeReductionThreshold))
	} else {
		fmt.Fprintf(&b, "- **Active human time reduction vs baseline**: N/A (0 baseline minutes)\n")
	}

	fmt.Fprintf(&b, "- **Quality counters**: %d/%d implementable accepted in <= %d corrections; %d/%d special cases escalated correctly\n\n",
		report.AcceptedWithinCorrectionLimit, report.ImplementableTasks, MaxCorrectionRounds,
		report.SpecialCasesEscalatedCorrectly, report.SpecialCaseTasks)

	fmt.Fprintf(&b, "## Budget & Cutoff Status\n\n")
	fmt.Fprintf(&b, "- **Alert level**: `%s`\n", report.Budget.AlertLevel)
	fmt.Fprintf(&b, "- **Effective external spend (recorded + pending)**: %s (%s recorded + %s pending)\n",
		report.Budget.EffectiveExternalUSD, report.Budget.ExternalVariableUSD, report.Budget.PendingExternalUSD)
	fmt.Fprintf(&b, "- **Authorized limit**: %s (remaining: %s)\n",
		report.Budget.AuthorizedLimitUSD, report.Budget.RemainingAuthorizedUSD)
	fmt.Fprintf(&b, "- **Allow new runs**: `%t` | **Mandatory USD 250 review required**: `%t`\n",
		report.Budget.AllowNewRuns, report.Budget.ReviewRequired)
	fmt.Fprintf(&b, "- **Billing caveat**: %s\n\n", report.Budget.BillingCaveat)

	fmt.Fprintf(&b, "## Host Resources & Energy\n\n")
	fmt.Fprintf(&b, "- **Samples**: %d | **Total duration**: %.1f s\n", report.ResourceSampleCount, report.TotalSampleDurationSec)
	fmt.Fprintf(&b, "- **Peaks**: CPU %.1f%% | Memory %.1f MiB | Disk %.1f MiB\n",
		report.MaxCPUPercent, report.MaxMemoryMiB, report.MaxDiskMiB)
	if len(report.EnergyMethods) > 0 {
		fmt.Fprintf(&b, "- **Estimated energy**: %.6f kWh (declared methods: %s; partial=%t)\n\n",
			report.EstimatedEnergyKWh, strings.Join(report.EnergyMethods, ", "), report.EnergyEstimatePartial)
	} else {
		fmt.Fprintf(&b, "- **Estimated energy**: N/A (no declared energy method; partial=%t)\n\n", report.EnergyEstimatePartial)
	}

	fmt.Fprintf(&b, "## Disclosures\n\n")
	for _, disc := range report.Disclosures {
		fmt.Fprintf(&b, "- %s\n", disc)
	}

	return b.String()
}

func passFailLabel(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}
