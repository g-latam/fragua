package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/g-latam/fragua/internal/api"
	"github.com/g-latam/fragua/internal/benchmark"
	"github.com/g-latam/fragua/internal/control"
	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/publisher"
	"github.com/g-latam/fragua/internal/recovery"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
)

type doctorCheck struct {
	Name    string `json:"name"`
	Passed  bool   `json:"passed"`
	Details string `json:"details"`
}

func (app *cliApp) runDoctor(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua doctor", stderr)
	manifestPath := fs.String("manifest", "infra/lima/factory.yaml", "Path to Lima sandbox manifest")
	factoryctlPath := fs.String("factoryctl", "infra/lima/factoryctl", "Path to factoryctl executable")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	checks := []doctorCheck{
		checkLimaManifest(*manifestPath),
		checkFactoryctl(*factoryctlPath),
	}

	allPassed := true
	for _, c := range checks {
		if !c.Passed {
			allPassed = false
		}
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, struct {
			OK     bool          `json:"ok"`
			Checks []doctorCheck `json:"checks"`
		}{
			OK:     allPassed,
			Checks: checks,
		}); err != nil {
			fmt.Fprintf(stderr, "fragua doctor: %v\n", err)
			return 1
		}
	} else {
		for _, c := range checks {
			status := "PASS"
			if !c.Passed {
				status = "FAIL"
			}
			fmt.Fprintf(stdout, "[%s] %s: %s\n", status, c.Name, c.Details)
		}
		if allPassed {
			fmt.Fprintln(stdout, "doctor: all checks passed")
		} else {
			fmt.Fprintln(stdout, "doctor: one or more checks failed")
		}
	}

	if !allPassed {
		return 1
	}
	return 0
}

func checkLimaManifest(path string) doctorCheck {
	if err := sandbox.ValidateLimaManifestFile(path); err != nil {
		return doctorCheck{
			Name:    "lima-manifest",
			Passed:  false,
			Details: err.Error(),
		}
	}
	return doctorCheck{
		Name:    "lima-manifest",
		Passed:  true,
		Details: fmt.Sprintf("validated %s", path),
	}
}

func checkFactoryctl(path string) doctorCheck {
	info, err := os.Stat(path)
	if err != nil {
		return doctorCheck{
			Name:    "factoryctl",
			Passed:  false,
			Details: fmt.Sprintf("stat %q: %v", path, err),
		}
	}
	if info.IsDir() {
		return doctorCheck{
			Name:    "factoryctl",
			Passed:  false,
			Details: fmt.Sprintf("%q is a directory, expected executable file", path),
		}
	}
	if info.Mode()&0o111 == 0 {
		return doctorCheck{
			Name:    "factoryctl",
			Passed:  false,
			Details: fmt.Sprintf("%q is not executable (mode %04o)", path, info.Mode().Perm()),
		}
	}
	return doctorCheck{
		Name:    "factoryctl",
		Passed:  true,
		Details: fmt.Sprintf("executable present at %s (mode %04o)", path, info.Mode().Perm()),
	}
}

func (app *cliApp) runTask(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printTaskUsage(stderr)
		return 2
	}
	switch args[0] {
	case "create":
		return app.runTaskCreate(args[1:], stdout, stderr)
	case "list":
		return app.runTaskList(args[1:], stdout, stderr)
	case "show":
		return app.runTaskShow(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printTaskUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "fragua task: unknown subcommand %q\n", args[0])
		printTaskUsage(stderr)
		return 2
	}
}

func printTaskUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: fragua task <create|list|show> [flags]")
}

type taskCreateOutput struct {
	state.Task
	BudgetUSD float64 `json:"budget_usd,omitempty"`
}

func (app *cliApp) runTaskCreate(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua task create", stderr)
	stateDir := fs.String("state-dir", "", "Path to durable state directory")
	project := fs.String("project", "", "Project identifier")
	taskID := fs.String("id", "", "Task identifier")
	title := fs.String("title", "", "Task title")
	description := fs.String("description", "", "Optional task description")
	budgetUSD := fs.Float64("budget-usd", 0, "Optional task budget in USD")
	actor := fs.String("actor", "cli-operator", "Actor recording task creation")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	if strings.TrimSpace(*stateDir) == "" || strings.TrimSpace(*project) == "" || strings.TrimSpace(*taskID) == "" || strings.TrimSpace(*title) == "" {
		fmt.Fprintln(stderr, "fragua task create: --state-dir, --project, --id, and --title are required")
		return 2
	}
	if math.IsNaN(*budgetUSD) || math.IsInf(*budgetUSD, 0) || *budgetUSD < 0 {
		fmt.Fprintf(stderr, "fragua task create: --budget-usd must be a finite non-negative number, got %v\n", *budgetUSD)
		return 2
	}

	store, err := app.openStore(*stateDir)
	if err != nil {
		fmt.Fprintf(stderr, "fragua task create: %v\n", err)
		return 1
	}

	created, err := store.CreateTask(state.Task{
		ID:          state.TaskID(*taskID),
		ProjectID:   state.ProjectID(*project),
		Title:       strings.TrimSpace(*title),
		Description: strings.TrimSpace(*description),
	}, strings.TrimSpace(*actor))
	if err != nil {
		fmt.Fprintf(stderr, "fragua task create: %v\n", err)
		return 1
	}

	if *budgetUSD > 0 {
		if err := store.RecordAuditEvent(created.ProjectID, created.ID, "task_budget_configured", strings.TrimSpace(*actor), map[string]any{
			"budget_usd": *budgetUSD,
		}); err != nil {
			fmt.Fprintf(stderr, "fragua task create: record budget audit event: %v\n", err)
			return 1
		}
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, taskCreateOutput{
			Task:      created,
			BudgetUSD: *budgetUSD,
		}); err != nil {
			fmt.Fprintf(stderr, "fragua task create: %v\n", err)
			return 1
		}
		return 0
	}

	if *budgetUSD > 0 {
		fmt.Fprintf(stdout, "created task %s/%s (%s) status=%s budget_usd=%.2f\n",
			created.ProjectID, created.ID, created.Title, created.ExecutionStatus, *budgetUSD)
	} else {
		fmt.Fprintf(stdout, "created task %s/%s (%s) status=%s\n",
			created.ProjectID, created.ID, created.Title, created.ExecutionStatus)
	}
	return 0
}

type taskListOutput struct {
	ProjectID state.ProjectID `json:"project_id,omitempty"`
	Tasks     []state.Task    `json:"tasks"`
}

func (app *cliApp) runTaskList(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua task list", stderr)
	stateDir := fs.String("state-dir", "", "Path to durable state directory")
	project := fs.String("project", "", "Optional project identifier filter")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	if strings.TrimSpace(*stateDir) == "" {
		fmt.Fprintln(stderr, "fragua task list: --state-dir is required")
		return 2
	}

	store, err := app.openStore(*stateDir)
	if err != nil {
		fmt.Fprintf(stderr, "fragua task list: %v\n", err)
		return 1
	}

	tasks := make([]state.Task, 0)
	if strings.TrimSpace(*project) != "" {
		listed, err := store.ListTasks(state.ProjectID(*project))
		if err != nil {
			fmt.Fprintf(stderr, "fragua task list: %v\n", err)
			return 1
		}
		tasks = append(tasks, listed...)
	} else {
		projects, err := listProjectIDs(*stateDir)
		if err != nil {
			fmt.Fprintf(stderr, "fragua task list: %v\n", err)
			return 1
		}
		for _, pid := range projects {
			listed, err := store.ListTasks(pid)
			if err != nil {
				fmt.Fprintf(stderr, "fragua task list: %v\n", err)
				return 1
			}
			tasks = append(tasks, listed...)
		}
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, taskListOutput{
			ProjectID: state.ProjectID(*project),
			Tasks:     tasks,
		}); err != nil {
			fmt.Fprintf(stderr, "fragua task list: %v\n", err)
			return 1
		}
		return 0
	}

	if len(tasks) == 0 {
		fmt.Fprintln(stdout, "no tasks found")
		return 0
	}
	for _, t := range tasks {
		fmt.Fprintf(stdout, "%s/%s\texecution=%s\tci=%s\tacceptance=%s\tplan=v%d\ttitle=%s\n",
			t.ProjectID, t.ID, t.ExecutionStatus, t.CIStatus, t.AcceptanceStatus, t.CurrentPlanVersion, t.Title)
	}
	return 0
}

// leaseSummary omits the secret lease token so CLI inspection never leaks lease credentials.
type leaseSummary struct {
	Owner       string    `json:"owner"`
	Active      bool      `json:"active"`
	AcquiredAt  time.Time `json:"acquired_at"`
	HeartbeatAt time.Time `json:"heartbeat_at"`
	ExpiresAt   time.Time `json:"expires_at"`
}

type uncertainOpView struct {
	AttemptID state.AttemptID          `json:"attempt_id"`
	Operation state.UncertainOperation `json:"operation"`
}

type taskShowOutput struct {
	Task                    state.Task          `json:"task"`
	LeaseActive             bool                `json:"lease_active"`
	Lease                   *leaseSummary       `json:"lease,omitempty"`
	LatestPlan              *state.PlanRevision `json:"latest_plan,omitempty"`
	HasValidPlanApproval    bool                `json:"has_valid_plan_approval"`
	HasValidPublishApproval bool                `json:"has_valid_publish_approval"`
	UncertainOps            []uncertainOpView   `json:"uncertain_ops,omitempty"`
}

func (app *cliApp) runTaskShow(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua task show", stderr)
	stateDir := fs.String("state-dir", "", "Path to durable state directory")
	project := fs.String("project", "", "Project identifier")
	taskID := fs.String("id", "", "Task identifier")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	if strings.TrimSpace(*stateDir) == "" || strings.TrimSpace(*project) == "" || strings.TrimSpace(*taskID) == "" {
		fmt.Fprintln(stderr, "fragua task show: --state-dir, --project, and --id are required")
		return 2
	}

	store, err := app.openStore(*stateDir)
	if err != nil {
		fmt.Fprintf(stderr, "fragua task show: %v\n", err)
		return 1
	}

	pid := state.ProjectID(*project)
	tid := state.TaskID(*taskID)

	task, err := store.GetTask(pid, tid)
	if err != nil {
		fmt.Fprintf(stderr, "fragua task show: %v\n", err)
		return 1
	}

	var leaseInfo *leaseSummary
	leaseActive := false
	lease, leaseErr := store.InspectLease(pid, tid)
	if leaseErr == nil {
		active, err := store.IsLeaseActive(pid, tid)
		if err != nil {
			fmt.Fprintf(stderr, "fragua task show: inspect lease status: %v\n", err)
			return 1
		}
		leaseActive = active
		leaseInfo = &leaseSummary{
			Owner:       lease.Owner,
			Active:      active,
			AcquiredAt:  lease.AcquiredAt,
			HeartbeatAt: lease.HeartbeatAt,
			ExpiresAt:   lease.ExpiresAt,
		}
	} else if !errors.Is(leaseErr, state.ErrLeaseNotFound) {
		fmt.Fprintf(stderr, "fragua task show: inspect lease: %v\n", leaseErr)
		return 1
	}

	var latestPlan *state.PlanRevision
	if p, ok := task.CurrentPlan(); ok {
		cp := p
		latestPlan = &cp
	}

	var uncertainOps []uncertainOpView
	for _, att := range task.Attempts {
		for _, op := range att.UncertainOps {
			uncertainOps = append(uncertainOps, uncertainOpView{
				AttemptID: att.ID,
				Operation: op,
			})
		}
	}

	out := taskShowOutput{
		Task:                    task,
		LeaseActive:             leaseActive,
		Lease:                   leaseInfo,
		LatestPlan:              latestPlan,
		HasValidPlanApproval:    task.HasValidPlanApproval(),
		HasValidPublishApproval: task.HasValidPublishApproval(),
		UncertainOps:            uncertainOps,
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, out); err != nil {
			fmt.Fprintf(stderr, "fragua task show: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "Task: %s/%s\n", task.ProjectID, task.ID)
	fmt.Fprintf(stdout, "Title: %s\n", task.Title)
	fmt.Fprintf(stdout, "Status: execution=%s ci=%s acceptance=%s\n", task.ExecutionStatus, task.CIStatus, task.AcceptanceStatus)
	if task.BaseSHA != "" || task.DiffSHA != "" || task.HeadSHA != "" {
		fmt.Fprintf(stdout, "SHAs: base=%s diff=%s head=%s\n", task.BaseSHA, task.DiffSHA, task.HeadSHA)
	}
	if leaseInfo != nil {
		fmt.Fprintf(stdout, "Lease: owner=%s active=%t expires_at=%s\n",
			leaseInfo.Owner, leaseInfo.Active, leaseInfo.ExpiresAt.Format(time.RFC3339))
	} else {
		fmt.Fprintln(stdout, "Lease: none")
	}
	if latestPlan != nil {
		fmt.Fprintf(stdout, "Latest Plan: v%d hash=%s summary=%q\n",
			latestPlan.Version, latestPlan.ContentHash, latestPlan.Summary)
	} else {
		fmt.Fprintln(stdout, "Latest Plan: none")
	}
	fmt.Fprintf(stdout, "Approvals: %d total (valid_plan=%t valid_publish=%t)\n",
		len(task.Approvals), out.HasValidPlanApproval, out.HasValidPublishApproval)
	for _, appRec := range task.Approvals {
		fmt.Fprintf(stdout, "  - %s scope=%s decision=%s by=%s (%s)\n",
			appRec.ID, appRec.Scope, appRec.Decision, appRec.Approver, appRec.ActorType)
	}
	fmt.Fprintf(stdout, "Uncertain Operations: %d\n", len(uncertainOps))
	for _, item := range uncertainOps {
		fmt.Fprintf(stdout, "  - [%s] %s kind=%s outcome=%s intent=%q\n",
			item.AttemptID, item.Operation.ID, item.Operation.Kind, item.Operation.Outcome, item.Operation.Intent)
	}
	return 0
}

func (app *cliApp) runPlan(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printPlanUsage(stderr)
		return 2
	}
	switch args[0] {
	case "record":
		return app.runPlanRecord(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printPlanUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "fragua plan: unknown subcommand %q\n", args[0])
		printPlanUsage(stderr)
		return 2
	}
}

func printPlanUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: fragua plan <record> [flags]")
}

type planRecordOutput struct {
	ProjectID   state.ProjectID `json:"project_id"`
	TaskID      state.TaskID    `json:"task_id"`
	PlanVersion int             `json:"plan_version"`
	PlanHash    string          `json:"plan_hash"`
	Summary     string          `json:"summary"`
	Files       []string        `json:"files,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
}

func (app *cliApp) runPlanRecord(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua plan record", stderr)
	stateDir := fs.String("state-dir", "", "Path to durable state directory")
	project := fs.String("project", "", "Project identifier")
	taskID := fs.String("task", "", "Task identifier")
	summary := fs.String("summary", "", "Plan summary text")
	filesRaw := fs.String("files", "", "Optional comma-separated list of target files")
	actor := fs.String("actor", "cli-operator", "Actor recording plan revision")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	cleanSummary := strings.TrimSpace(*summary)
	if strings.TrimSpace(*stateDir) == "" || strings.TrimSpace(*project) == "" || strings.TrimSpace(*taskID) == "" || cleanSummary == "" {
		fmt.Fprintln(stderr, "fragua plan record: --state-dir, --project, --task, and --summary are required")
		return 2
	}

	files := parseCSVList(*filesRaw)
	planHash := computePlanHash(cleanSummary, files)

	store, err := app.openStore(*stateDir)
	if err != nil {
		fmt.Fprintf(stderr, "fragua plan record: %v\n", err)
		return 1
	}

	rev, err := store.RecordPlan(state.ProjectID(*project), state.TaskID(*taskID), state.PlanRevision{
		Summary:     cleanSummary,
		ContentHash: planHash,
	}, strings.TrimSpace(*actor))
	if err != nil {
		fmt.Fprintf(stderr, "fragua plan record: %v\n", err)
		return 1
	}

	out := planRecordOutput{
		ProjectID:   state.ProjectID(*project),
		TaskID:      state.TaskID(*taskID),
		PlanVersion: rev.Version,
		PlanHash:    rev.ContentHash,
		Summary:     rev.Summary,
		Files:       files,
		CreatedAt:   rev.CreatedAt,
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, out); err != nil {
			fmt.Fprintf(stderr, "fragua plan record: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "plan_version=%d plan_hash=%s\n", out.PlanVersion, out.PlanHash)
	return 0
}

func parseCSVList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func computePlanHash(summary string, files []string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(summary))
	if len(files) > 0 {
		b.WriteString("\nfiles:\n")
		for _, f := range files {
			b.WriteString(f)
			b.WriteByte('\n')
		}
	}
	return state.ComputeSHA256([]byte(b.String()))
}

func (app *cliApp) runApprove(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printApproveUsage(stderr)
		return 2
	}
	switch args[0] {
	case "plan":
		return app.runApprovePlan(args[1:], stdout, stderr)
	case "publish":
		return app.runApprovePublish(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printApproveUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "fragua approve: unknown subcommand %q\n", args[0])
		printApproveUsage(stderr)
		return 2
	}
}

func printApproveUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: fragua approve <plan|publish> [flags]")
}

func (app *cliApp) runApprovePlan(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua approve plan", stderr)
	stateDir := fs.String("state-dir", "", "Path to durable state directory")
	project := fs.String("project", "", "Project identifier")
	taskID := fs.String("task", "", "Task identifier")
	planVersion := fs.Int("version", 0, "Exact plan revision version to approve")
	planHash := fs.String("hash", "", "Exact plan content SHA-256 hash to approve")
	by := fs.String("by", "", "Human operator identifier")
	note := fs.String("note", "", "Optional approval note")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	if strings.TrimSpace(*stateDir) == "" ||
		strings.TrimSpace(*project) == "" ||
		strings.TrimSpace(*taskID) == "" ||
		*planVersion <= 0 ||
		strings.TrimSpace(*planHash) == "" ||
		strings.TrimSpace(*by) == "" {
		fmt.Fprintln(stderr, "fragua approve plan: --state-dir, --project, --task, --version (> 0), --hash, and --by are required")
		return 2
	}

	store, err := app.openStore(*stateDir)
	if err != nil {
		fmt.Fprintf(stderr, "fragua approve plan: %v\n", err)
		return 1
	}

	approvalID, err := generateApprovalID("app-plan")
	if err != nil {
		fmt.Fprintf(stderr, "fragua approve plan: %v\n", err)
		return 1
	}

	recorded, err := store.RecordApproval(state.ProjectID(*project), state.TaskID(*taskID), state.Approval{
		ID:          approvalID,
		Scope:       state.ApprovalScopePlan,
		Approver:    strings.TrimSpace(*by),
		ActorType:   state.ActorHuman,
		PlanVersion: *planVersion,
		PlanHash:    strings.TrimSpace(*planHash),
		Decision:    state.DecisionApproved,
		Reason:      strings.TrimSpace(*note),
	})
	if err != nil {
		fmt.Fprintf(stderr, "fragua approve plan: %v\n", err)
		return 1
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, recorded); err != nil {
			fmt.Fprintf(stderr, "fragua approve plan: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "approved plan %s/%s v%d (hash=%s) by=%s id=%s\n",
		*project, *taskID, recorded.PlanVersion, recorded.PlanHash, recorded.Approver, recorded.ID)
	return 0
}

func (app *cliApp) runApprovePublish(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua approve publish", stderr)
	stateDir := fs.String("state-dir", "", "Path to durable state directory")
	project := fs.String("project", "", "Project identifier")
	taskID := fs.String("task", "", "Task identifier")
	diffSHA := fs.String("diff-sha", "", "Exact diff SHA to bind publish approval")
	headSHA := fs.String("head-sha", "", "Exact head commit SHA to bind publish approval")
	by := fs.String("by", "", "Human operator identifier")
	note := fs.String("note", "", "Optional approval note")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	cleanDiff := strings.TrimSpace(*diffSHA)
	cleanHead := strings.TrimSpace(*headSHA)
	if strings.TrimSpace(*stateDir) == "" ||
		strings.TrimSpace(*project) == "" ||
		strings.TrimSpace(*taskID) == "" ||
		cleanDiff == "" ||
		cleanHead == "" ||
		strings.TrimSpace(*by) == "" {
		fmt.Fprintln(stderr, "fragua approve publish: --state-dir, --project, --task, --diff-sha, --head-sha, and --by are required")
		return 2
	}

	store, err := app.openStore(*stateDir)
	if err != nil {
		fmt.Fprintf(stderr, "fragua approve publish: %v\n", err)
		return 1
	}

	approvalID, err := generateApprovalID("app-pub")
	if err != nil {
		fmt.Fprintf(stderr, "fragua approve publish: %v\n", err)
		return 1
	}

	recorded, err := store.RecordApproval(state.ProjectID(*project), state.TaskID(*taskID), state.Approval{
		ID:           approvalID,
		Scope:        state.ApprovalScopePublish,
		Approver:     strings.TrimSpace(*by),
		ActorType:    state.ActorHuman,
		TargetSHA:    cleanHead,
		BoundDiffSHA: cleanDiff,
		BoundHeadSHA: cleanHead,
		Decision:     state.DecisionApproved,
		Reason:       strings.TrimSpace(*note),
	})
	if err != nil {
		fmt.Fprintf(stderr, "fragua approve publish: %v\n", err)
		return 1
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, recorded); err != nil {
			fmt.Fprintf(stderr, "fragua approve publish: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "approved publish %s/%s diff_sha=%s head_sha=%s by=%s id=%s\n",
		*project, *taskID, recorded.BoundDiffSHA, recorded.BoundHeadSHA, recorded.Approver, recorded.ID)
	return 0
}

type reconcileOutput struct {
	ProjectID state.ProjectID             `json:"project_id"`
	Outcomes  []recovery.ReconcileOutcome `json:"outcomes"`
}

func (app *cliApp) runReconcile(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua reconcile", stderr)
	stateDir := fs.String("state-dir", "", "Path to durable state directory")
	project := fs.String("project", "", "Project identifier")
	staleThreshold := fs.Duration("stale-threshold", 5*time.Minute, "Heartbeat staleness threshold")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	if strings.TrimSpace(*stateDir) == "" || strings.TrimSpace(*project) == "" {
		fmt.Fprintln(stderr, "fragua reconcile: --state-dir and --project are required")
		return 2
	}
	if *staleThreshold <= 0 {
		fmt.Fprintf(stderr, "fragua reconcile: --stale-threshold must be > 0, got %s\n", *staleThreshold)
		return 2
	}

	store, err := app.openStore(*stateDir)
	if err != nil {
		fmt.Fprintf(stderr, "fragua reconcile: %v\n", err)
		return 1
	}

	checkpoints, err := recovery.NewCheckpointStore(*stateDir, recovery.WithCheckpointClock(app.now))
	if err != nil {
		fmt.Fprintf(stderr, "fragua reconcile: %v\n", err)
		return 1
	}

	reconciler, err := recovery.NewReconciler(store, checkpoints, app.sandboxRunner, app.processInspector, app.now)
	if err != nil {
		fmt.Fprintf(stderr, "fragua reconcile: %v\n", err)
		return 1
	}

	pid := state.ProjectID(*project)
	outcomes, err := reconciler.ReconcileProject(context.Background(), pid, *staleThreshold)
	if err != nil {
		fmt.Fprintf(stderr, "fragua reconcile: %v\n", err)
		return 1
	}
	if outcomes == nil {
		outcomes = []recovery.ReconcileOutcome{}
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, reconcileOutput{
			ProjectID: pid,
			Outcomes:  outcomes,
		}); err != nil {
			fmt.Fprintf(stderr, "fragua reconcile: %v\n", err)
			return 1
		}
		return 0
	}

	if len(outcomes) == 0 {
		fmt.Fprintf(stdout, "reconcile %s: no tasks found\n", pid)
		return 0
	}
	for _, o := range outcomes {
		fmt.Fprintf(stdout, "%s/%s\t%s->%s\taction=%s\treason=%s\n",
			o.ProjectID, o.TaskID, o.PreviousStatus, o.NewStatus, o.Action, o.Reason)
	}
	return 0
}

func (app *cliApp) runStop(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua stop", stderr)
	stateDir := fs.String("state-dir", "", "Path to durable state directory")
	project := fs.String("project", "", "Project identifier")
	taskID := fs.String("task", "", "Task identifier")
	by := fs.String("by", "", "Human operator identifier")
	reason := fs.String("reason", "", "Reason for local stop")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	if strings.TrimSpace(*stateDir) == "" ||
		strings.TrimSpace(*project) == "" ||
		strings.TrimSpace(*taskID) == "" ||
		strings.TrimSpace(*by) == "" ||
		strings.TrimSpace(*reason) == "" {
		fmt.Fprintln(stderr, "fragua stop: --state-dir, --project, --task, --by, and --reason are required")
		return 2
	}

	store, err := app.openStore(*stateDir)
	if err != nil {
		fmt.Fprintf(stderr, "fragua stop: %v\n", err)
		return 1
	}

	ctrl, err := control.NewStopController(control.StopControllerConfig{
		Store:       store,
		LatchDir:    *stateDir,
		Sandbox:     app.sandboxRunner,
		ProcessTree: app.processTree,
		Clock:       app.now,
	})
	if err != nil {
		fmt.Fprintf(stderr, "fragua stop: %v\n", err)
		return 1
	}

	report, stopErr := ctrl.StopTask(context.Background(), control.StopRequest{
		ProjectID: state.ProjectID(*project),
		TaskID:    state.TaskID(*taskID),
		Actor:     strings.TrimSpace(*by),
		Reason:    strings.TrimSpace(*reason),
	})
	if stopErr != nil && !report.StopLatchPersisted {
		fmt.Fprintf(stderr, "fragua stop: %v\n", stopErr)
		return 1
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, report); err != nil {
			fmt.Fprintf(stderr, "fragua stop: %v\n", err)
			return 1
		}
	} else {
		fmt.Fprintf(stdout, "stop %s/%s: execution_status=%s confirmed_stopped=%t external_reverted=%t stop_latch_persisted=%t\n",
			report.ProjectID, report.TaskID, report.ExecutionStatus, report.ConfirmedStopped, report.ExternalReverted, report.StopLatchPersisted)
		fmt.Fprintln(stdout, "note: local stop never reverts remote GitHub commits or PRs (external_reverted=false)")
		if len(report.PotentiallyCompletedOps) > 0 {
			ids := make([]string, 0, len(report.PotentiallyCompletedOps))
			for _, op := range report.PotentiallyCompletedOps {
				ids = append(ids, op.ID)
			}
			fmt.Fprintf(stdout, "potentially_completed_ops: %s\n", strings.Join(ids, ", "))
		}
		if report.ExplicitFailure != "" {
			fmt.Fprintf(stdout, "explicit_failure: %s\n", report.ExplicitFailure)
		}
	}

	if stopErr != nil {
		fmt.Fprintf(stderr, "fragua stop: %v\n", stopErr)
		return 1
	}
	return 0
}

func (app *cliApp) runReport(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua report", stderr)
	ledgerPath := fs.String("ledger", "", "Path to persisted telemetry ledger JSON snapshot")
	format := fs.String("format", "markdown", "Output format: markdown or json")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	if strings.TrimSpace(*ledgerPath) == "" {
		fmt.Fprintln(stderr, "fragua report: --ledger is required")
		return 2
	}

	normFormat := strings.ToLower(strings.TrimSpace(*format))
	if normFormat != "markdown" && normFormat != "json" {
		fmt.Fprintf(stderr, "fragua report: unsupported --format %q (expected markdown or json)\n", *format)
		return 2
	}

	collector, err := telemetry.LoadJSON(*ledgerPath)
	if err != nil {
		fmt.Fprintf(stderr, "fragua report: %v\n", err)
		return 1
	}

	report, err := telemetry.BuildReport(collector, telemetry.ReportOptions{
		GeneratedAt: app.now(),
	})
	if err != nil {
		fmt.Fprintf(stderr, "fragua report: %v\n", err)
		return 1
	}

	if normFormat == "json" {
		raw, err := telemetry.MarshalJSON(report)
		if err != nil {
			fmt.Fprintf(stderr, "fragua report: %v\n", err)
			return 1
		}
		if _, err := stdout.Write(raw); err != nil {
			fmt.Fprintf(stderr, "fragua report: %v\n", err)
			return 1
		}
		return 0
	}

	if _, err := io.WriteString(stdout, telemetry.RenderMarkdown(report)); err != nil {
		fmt.Fprintf(stderr, "fragua report: %v\n", err)
		return 1
	}
	return 0
}

func (app *cliApp) runServe(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua serve", stderr)
	stateDir := fs.String("state-dir", "", "Path to durable state directory")
	addr := fs.String("addr", "127.0.0.1:8787", "Loopback-only listen address (127.0.0.1:<port>, [::1]:<port>, or localhost:<port>)")
	tokenEnv := fs.String("token-env", "FRAGUA_API_TOKEN", "Environment variable holding the Bearer API token")
	ledgerPath := fs.String("ledger", "", "Optional telemetry ledger JSON path for task detail enrichment")
	manifestPath := fs.String("manifest", api.DefaultManifestPath, "Path to Lima sandbox manifest for /api/v1/doctor")
	factoryctlPath := fs.String("factoryctl", api.DefaultFactoryCtlPath, "Path to factoryctl executable for /api/v1/doctor")
	tasksDir := fs.String("tasks-dir", benchmark.DefaultTasksDir, "Default 10-task benchmark catalog directory for /api/v1/benchmark/run")
	repoDir := fs.String("repo-dir", benchmark.DefaultRepoDir, "Default baseline benchmark repository directory for /api/v1/benchmark/run")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	if strings.TrimSpace(*stateDir) == "" {
		fmt.Fprintln(stderr, "fragua serve: --state-dir is required")
		return 2
	}

	envName := strings.TrimSpace(*tokenEnv)
	if envName == "" || strings.ContainsAny(envName, " \t\r\n=") {
		fmt.Fprintf(stderr, "fragua serve: invalid --token-env %q\n", *tokenEnv)
		return 2
	}

	if err := api.ValidateLoopbackAddr(*addr); err != nil {
		fmt.Fprintf(stderr, "fragua serve: %v\n", err)
		return 1
	}

	token := app.getenv(envName)
	if token == "" {
		fmt.Fprintf(stderr, "fragua serve: environment variable %s is empty; set a bearer token of at least %d characters\n",
			envName, api.MinBearerTokenLength)
		return 1
	}
	authCfg := api.AuthConfig{BearerToken: token}
	if err := authCfg.Validate(); err != nil {
		fmt.Fprintf(stderr, "fragua serve: invalid bearer token in %s: %v\n", envName, err)
		return 1
	}

	store, err := app.openStore(*stateDir)
	if err != nil {
		fmt.Fprintf(stderr, "fragua serve: %v\n", err)
		return 1
	}

	var collector *telemetry.Collector
	if strings.TrimSpace(*ledgerPath) != "" {
		collector, err = telemetry.LoadJSON(*ledgerPath)
		if err != nil {
			fmt.Fprintf(stderr, "fragua serve: load telemetry ledger: %v\n", err)
			return 1
		}
	} else {
		collector = telemetry.NewCollector()
	}

	checkpoints, err := recovery.NewCheckpointStore(*stateDir, recovery.WithCheckpointClock(app.now))
	if err != nil {
		fmt.Fprintf(stderr, "fragua serve: init checkpoint store: %v\n", err)
		return 1
	}
	reconciler, err := recovery.NewReconciler(store, checkpoints, app.sandboxRunner, app.processInspector, app.now)
	if err != nil {
		fmt.Fprintf(stderr, "fragua serve: init reconciler: %v\n", err)
		return 1
	}
	stopCtrl, err := control.NewStopController(control.StopControllerConfig{
		Store:       store,
		LatchDir:    *stateDir,
		Sandbox:     app.sandboxRunner,
		ProcessTree: app.processTree,
		Clock:       app.now,
	})
	if err != nil {
		fmt.Fprintf(stderr, "fragua serve: init stop controller: %v\n", err)
		return 1
	}

	resolvedTasksDir := resolveExistingBenchmarkDir(*tasksDir, app.getenv("FRAGUA_TASKS_DIR"), *manifestPath, benchmark.DefaultTasksDir)
	resolvedRepoDir := resolveExistingBenchmarkDir(*repoDir, app.getenv("FRAGUA_REPO_DIR"), *manifestPath, benchmark.DefaultRepoDir)

	srvCfg := api.ServerConfig{
		Addr:              *addr,
		Auth:              authCfg,
		Store:             store,
		Telemetry:         collector,
		StateDir:          *stateDir,
		ManifestPath:      *manifestPath,
		FactoryCtlPath:    *factoryctlPath,
		Reconciler:        reconciler,
		StopController:    stopCtrl,
		Clock:             app.now,
		Getenv:            app.getenv,
		HTTPClient:        app.httpClient,
		BenchmarkVerifier: app.benchmarkVerifier,
		DefaultTasksDir:   resolvedTasksDir,
		DefaultRepoDir:    resolvedRepoDir,
	}
	if app.modelProvider != nil {
		srvCfg.ModelProviderFactory = func(api.ModelProviderRequest) (model.Provider, error) {
			return app.modelProvider, nil
		}
	}
	if app.sandboxRunner != nil {
		srvCfg.SandboxRunnerFactory = func(api.SandboxRunnerRequest) (sandbox.Runner, error) {
			return app.sandboxRunner, nil
		}
	}
	if app.gitPusher != nil {
		srvCfg.GitPusherFactory = func(api.GitPusherRequest) (publisher.GitPusher, error) {
			return app.gitPusher, nil
		}
	}
	if app.githubClient != nil {
		srvCfg.GitHubClientFactory = func(api.GitHubClientRequest) (publisher.GitHubClient, error) {
			return app.githubClient, nil
		}
	}

	srv, err := api.NewServer(srvCfg)
	if err != nil {
		fmt.Fprintf(stderr, "fragua serve: %v\n", err)
		return 1
	}

	// Never log the token value itself; only report the address and env var name.
	fmt.Fprintf(stdout, "fragua: serving local API on http://%s (auth=bearer env=%s)\n", *addr, envName)

	serveFn := app.serveFn
	if serveFn == nil {
		serveFn = defaultServe
	}
	if err := serveFn(*addr, srv.Handler()); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(stderr, "fragua serve: %v\n", err)
		return 1
	}
	return 0
}

func resolveExistingBenchmarkDir(flagVal, envVal, manifestPath, defaultRel string) string {
	candidates := make([]string, 0, 6)
	if trimmed := strings.TrimSpace(flagVal); trimmed != "" && trimmed != defaultRel {
		return trimmed
	}
	if trimmed := strings.TrimSpace(envVal); trimmed != "" {
		candidates = append(candidates, trimmed)
	}
	if trimmed := strings.TrimSpace(flagVal); trimmed != "" {
		candidates = append(candidates, trimmed)
	}
	if m := strings.TrimSpace(manifestPath); m != "" {
		absManifest, err := filepath.Abs(m)
		if err == nil {
			// Manifest is typically <repo>/infra/lima/factory.yaml
			repoCandidate := filepath.Dir(filepath.Dir(filepath.Dir(absManifest)))
			candidates = append(candidates, filepath.Join(repoCandidate, defaultRel))
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		dir := cwd
		for i := 0; i < 4; i++ {
			candidates = append(candidates, filepath.Join(dir, defaultRel))
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	for _, cand := range candidates {
		if info, err := os.Stat(cand); err == nil && info.IsDir() {
			return cand
		}
	}
	if trimmed := strings.TrimSpace(flagVal); trimmed != "" {
		return trimmed
	}
	return defaultRel
}
