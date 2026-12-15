package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/g-latam/fragua/internal/control"
	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/model/openai"
	"github.com/g-latam/fragua/internal/publisher"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
	"github.com/g-latam/fragua/internal/worker"
)

const (
	maxSmokeBudgetUSD = 1.00
	defaultMockModel  = "mock-phase0"
	defaultOpenAIMod  = "gpt-5-mini"
)

func (app *cliApp) runModel(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printModelUsage(stderr)
		return 2
	}
	switch args[0] {
	case "smoke":
		return app.runModelSmoke(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printModelUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "fragua model: unknown subcommand %q\n", args[0])
		printModelUsage(stderr)
		return 2
	}
}

func printModelUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: fragua model <smoke> [flags]")
}

type modelSmokeLedgerStatus struct {
	TotalCalls      int           `json:"total_calls"`
	SuccessfulCalls int           `json:"successful_calls"`
	FailedCalls     int           `json:"failed_calls"`
	TotalCostUSD    model.CostUSD `json:"total_cost_usd"`
	RemainingUSD    model.CostUSD `json:"remaining_usd"`
	HardCapUSD      model.CostUSD `json:"hard_cap_usd"`
	PersistedPath   string        `json:"persisted_path,omitempty"`
}

type modelSmokeOutput struct {
	Provider            string                 `json:"provider"`
	Model               string                 `json:"model"`
	FinishReason        model.FinishReason     `json:"finish_reason"`
	ToolCalls           []model.ToolCall       `json:"tool_calls,omitempty"`
	Usage               model.Usage            `json:"usage"`
	TotalTokens         int                    `json:"total_tokens"`
	CostUSD             model.CostUSD          `json:"cost_usd"`
	SecretGuardVerified bool                   `json:"secret_guard_verified"`
	Ledger              modelSmokeLedgerStatus `json:"ledger"`
}

func (app *cliApp) runModelSmoke(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua model smoke", stderr)
	providerFlag := fs.String("provider", "mock", "Model provider: mock or openai")
	modelFlag := fs.String("model", "", "Model identifier (default: mock-phase0 for mock, gpt-5-mini for openai)")
	apiKeyEnv := fs.String("api-key-env", "OPENAI_API_KEY", "Environment variable holding the provider API key")
	baseURL := fs.String("base-url", "", "Optional OpenAI-compatible base URL override")
	inputPrice := fs.Float64("input-price", 0.25, "Input price in USD per 1M tokens")
	outputPrice := fs.Float64("output-price", 2.00, "Output price in USD per 1M tokens")
	maxUSD := fs.Float64("max-usd", 0.05, "Maximum USD budget cap for smoke run (<= 1.00)")
	ledgerPath := fs.String("ledger", "", "Optional path to persist telemetry collector JSON")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	providerName := strings.ToLower(strings.TrimSpace(*providerFlag))
	if providerName != "mock" && providerName != "openai" {
		fmt.Fprintf(stderr, "fragua model smoke: unsupported --provider %q (expected mock or openai)\n", *providerFlag)
		return 2
	}
	envName := strings.TrimSpace(*apiKeyEnv)
	if !isValidEnvVarName(envName) {
		fmt.Fprintf(stderr, "fragua model smoke: invalid --api-key-env %q\n", *apiKeyEnv)
		return 2
	}
	if !isFiniteNonNegative(*inputPrice) || !isFiniteNonNegative(*outputPrice) {
		fmt.Fprintln(stderr, "fragua model smoke: --input-price and --output-price must be finite non-negative numbers")
		return 2
	}
	if !isFinitePositive(*maxUSD) || *maxUSD > maxSmokeBudgetUSD {
		fmt.Fprintf(stderr, "fragua model smoke: --max-usd must be > 0 and <= %.2f, got %v\n", maxSmokeBudgetUSD, *maxUSD)
		return 2
	}

	modelID := strings.TrimSpace(*modelFlag)
	if modelID == "" {
		if providerName == "openai" {
			modelID = defaultOpenAIMod
		} else {
			modelID = defaultMockModel
		}
	}

	// Verify ScanRequestForSecrets pre-flight guard is active before dispatching.
	secretGuardVerified := verifyModelSecretGuardActive()
	if !secretGuardVerified {
		fmt.Fprintln(stderr, "fragua model smoke: pre-flight secret guard self-check failed")
		return 1
	}

	pricing := model.PricingTable{
		modelID: {
			InputPerMillionUSD:  *inputPrice,
			OutputPerMillionUSD: *outputPrice,
		},
	}
	ledger, err := model.NewLedger(model.BudgetPolicy{
		SoftWarningUSD: model.CostUSD(*maxUSD),
		HardCapUSD:     model.CostUSD(*maxUSD),
		CeilingUSD:     model.Phase0CeilingUSD,
	}, pricing)
	if err != nil {
		fmt.Fprintf(stderr, "fragua model smoke: configure ledger: %v\n", err)
		return 1
	}

	provider, err := app.buildSmokeProvider(providerName, modelID, envName, *baseURL)
	if err != nil {
		fmt.Fprintf(stderr, "fragua model smoke: %v\n", err)
		return 1
	}

	client, err := model.NewGuardedClient(provider, ledger)
	if err != nil {
		fmt.Fprintf(stderr, "fragua model smoke: %v\n", err)
		return 1
	}

	collector, err := loadOrNewCollector(strings.TrimSpace(*ledgerPath))
	if err != nil {
		fmt.Fprintf(stderr, "fragua model smoke: load ledger: %v\n", err)
		return 1
	}
	const smokeTaskID = "model-smoke"
	ensureCollectorTask(collector, smokeTaskID)

	smokeReq := model.Request{
		Model: modelID,
		Messages: []model.Message{
			{
				Role:    model.RoleSystem,
				Content: `You are running a Fragua Phase 0 structured tool-call smoke test. Call read_file with {"path":"README.md"}.`,
			},
			{
				Role:    model.RoleUser,
				Content: "Call read_file for README.md to verify structured tool calling.",
			},
		},
		Tools: []model.ToolDefinition{
			{
				Name:        worker.ToolReadFile,
				Description: "Read a workspace-relative file",
				Parameters: map[string]model.ToolParamSchema{
					"path": {
						Type:        model.ParamTypeString,
						Description: "Workspace-relative file path",
						Required:    true,
					},
				},
			},
		},
		MaxOutputTokens: 128,
		Metadata: map[string]string{
			"purpose": "phase0-model-smoke",
		},
	}

	resp, callErr := client.Complete(context.Background(), smokeReq)
	snap := ledger.Snapshot()

	if callErr != nil {
		_ = collector.RecordModelCall(smokeTaskID, snap.TotalInputTokens, snap.TotalOutputTokens, snap.TotalCostUSD, false)
		_ = collector.RecordAttempt(smokeTaskID, false)
		if p := strings.TrimSpace(*ledgerPath); p != "" {
			_ = collector.SaveJSON(p)
		}
		fmt.Fprintf(stderr, "fragua model smoke: %v\n", callErr)
		return 1
	}

	if err := collector.RecordModelCall(smokeTaskID, resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Cost, true); err != nil {
		fmt.Fprintf(stderr, "fragua model smoke: record telemetry call: %v\n", err)
		return 1
	}
	if err := collector.RecordAttempt(smokeTaskID, true); err != nil {
		fmt.Fprintf(stderr, "fragua model smoke: record telemetry attempt: %v\n", err)
		return 1
	}

	persistedPath := strings.TrimSpace(*ledgerPath)
	if persistedPath != "" {
		if err := collector.SaveJSON(persistedPath); err != nil {
			fmt.Fprintf(stderr, "fragua model smoke: save telemetry ledger: %v\n", err)
			return 1
		}
	}

	out := modelSmokeOutput{
		Provider:            resp.Provider,
		Model:               resp.Model,
		FinishReason:        resp.FinishReason,
		ToolCalls:           resp.ToolCalls,
		Usage:               resp.Usage,
		TotalTokens:         resp.Usage.TotalTokens(),
		CostUSD:             resp.Cost,
		SecretGuardVerified: secretGuardVerified,
		Ledger: modelSmokeLedgerStatus{
			TotalCalls:      snap.TotalCalls,
			SuccessfulCalls: snap.SuccessfulCalls,
			FailedCalls:     snap.FailedCalls,
			TotalCostUSD:    snap.TotalCostUSD,
			RemainingUSD:    snap.RemainingUSD,
			HardCapUSD:      snap.HardCapUSD,
			PersistedPath:   persistedPath,
		},
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, out); err != nil {
			fmt.Fprintf(stderr, "fragua model smoke: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "model smoke: provider=%s model=%s finish_reason=%s tool_calls=%d tokens=%d (in=%d out=%d) cost=%s secret_guard=verified\n",
		out.Provider, out.Model, out.FinishReason, len(out.ToolCalls), out.TotalTokens, out.Usage.InputTokens, out.Usage.OutputTokens, out.CostUSD)
	fmt.Fprintf(stdout, "ledger: calls=%d ok=%d failed=%d total_cost=%s remaining=%s cap=%s\n",
		out.Ledger.TotalCalls, out.Ledger.SuccessfulCalls, out.Ledger.FailedCalls,
		out.Ledger.TotalCostUSD, out.Ledger.RemainingUSD, out.Ledger.HardCapUSD)
	return 0
}

func (app *cliApp) buildSmokeProvider(providerName, modelID, envName, baseURL string) (model.Provider, error) {
	if app.modelProvider != nil {
		return app.modelProvider, nil
	}
	switch providerName {
	case "mock":
		return model.NewMockProvider("mock", model.MockStep{
			Response: model.Response{
				ID:       "smoke-mock-1",
				Provider: "mock",
				Model:    modelID,
				ToolCalls: []model.ToolCall{
					{
						ID:        "call-smoke-1",
						Name:      worker.ToolReadFile,
						Arguments: json.RawMessage(`{"path":"README.md"}`),
					},
				},
				Usage: model.Usage{
					InputTokens:  42,
					OutputTokens: 18,
				},
				FinishReason: model.FinishToolCalls,
			},
		}), nil
	case "openai":
		apiKey := strings.TrimSpace(app.getenv(envName))
		if apiKey == "" {
			return nil, fmt.Errorf("environment variable %s is empty; set a dedicated pilot API key before calling openai", envName)
		}
		return openai.NewAdapter(openai.Config{
			BaseURL:    baseURL,
			APIKey:     apiKey,
			Model:      modelID,
			HTTPClient: app.httpClient,
		})
	default:
		return nil, fmt.Errorf("unsupported provider %q", providerName)
	}
}

type runCommandOutput struct {
	ProjectID         state.ProjectID       `json:"project_id"`
	TaskID            state.TaskID          `json:"task_id"`
	AttemptID         state.AttemptID       `json:"attempt_id"`
	ExecutionStatus   state.ExecutionStatus `json:"execution_status"`
	Provider          string                `json:"provider"`
	Model             string                `json:"model"`
	Sandbox           string                `json:"sandbox"`
	Steps             int                   `json:"steps"`
	ToolCallsExecuted int                   `json:"tool_calls_executed"`
	InputTokens       int                   `json:"input_tokens"`
	OutputTokens      int                   `json:"output_tokens"`
	TotalTokens       int                   `json:"total_tokens"`
	TotalCostUSD      model.CostUSD         `json:"total_cost_usd"`
	DurationMS        int64                 `json:"duration_ms"`
	FinalResponse     string                `json:"final_response,omitempty"`
	LedgerPath        string                `json:"ledger_path,omitempty"`
}

func (app *cliApp) runWorker(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua run", stderr)
	stateDir := fs.String("state-dir", "", "Path to durable state directory")
	project := fs.String("project", "", "Project identifier")
	taskID := fs.String("task", "", "Task identifier")
	workspace := fs.String("workspace", "", "Path to local task workspace directory")
	prompt := fs.String("prompt", "", "Task execution prompt")
	providerFlag := fs.String("provider", "mock", "Model provider: mock or openai")
	modelFlag := fs.String("model", "", "Model identifier (default: mock-phase0 for mock, gpt-5-mini for openai)")
	apiKeyEnv := fs.String("api-key-env", "OPENAI_API_KEY", "Environment variable holding the provider API key")
	baseURL := fs.String("base-url", "", "Optional OpenAI-compatible base URL override")
	sandboxFlag := fs.String("sandbox", "mock", "Sandbox backend: mock or lima")
	limaHome := fs.String("lima-home", "", "Isolated FRAGUA_LIMA_HOME directory (required for --sandbox lima)")
	limaInstance := fs.String("lima-instance", "fragua-sandbox", "Lima VM instance name")
	manifestPath := fs.String("manifest", "infra/lima/factory.yaml", "Path to Lima sandbox manifest")
	factoryctlPath := fs.String("factoryctl", "infra/lima/factoryctl", "Path to factoryctl executable")
	ledgerPath := fs.String("ledger", "", "Optional path to persist telemetry collector JSON")
	maxSteps := fs.Int("max-steps", 12, "Maximum bounded worker loop steps")
	maxUSD := fs.Float64("max-usd", 1.00, "Maximum USD model budget cap for this run")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	if strings.TrimSpace(*stateDir) == "" ||
		strings.TrimSpace(*project) == "" ||
		strings.TrimSpace(*taskID) == "" ||
		strings.TrimSpace(*workspace) == "" ||
		strings.TrimSpace(*prompt) == "" {
		fmt.Fprintln(stderr, "fragua run: --state-dir, --project, --task, --workspace, and --prompt are required")
		return 2
	}

	providerName := strings.ToLower(strings.TrimSpace(*providerFlag))
	if providerName != "mock" && providerName != "openai" {
		fmt.Fprintf(stderr, "fragua run: unsupported --provider %q (expected mock or openai)\n", *providerFlag)
		return 2
	}
	sandboxName := strings.ToLower(strings.TrimSpace(*sandboxFlag))
	if sandboxName != "mock" && sandboxName != "lima" {
		fmt.Fprintf(stderr, "fragua run: unsupported --sandbox %q (expected mock or lima)\n", *sandboxFlag)
		return 2
	}
	envName := strings.TrimSpace(*apiKeyEnv)
	if !isValidEnvVarName(envName) {
		fmt.Fprintf(stderr, "fragua run: invalid --api-key-env %q\n", *apiKeyEnv)
		return 2
	}
	if *maxSteps <= 0 {
		fmt.Fprintf(stderr, "fragua run: --max-steps must be > 0, got %d\n", *maxSteps)
		return 2
	}
	if !isFinitePositive(*maxUSD) || *maxUSD > float64(model.Phase0CeilingUSD) {
		fmt.Fprintf(stderr, "fragua run: --max-usd must be > 0 and <= %.2f, got %v\n", float64(model.Phase0CeilingUSD), *maxUSD)
		return 2
	}

	modelID := strings.TrimSpace(*modelFlag)
	if modelID == "" {
		if providerName == "openai" {
			modelID = defaultOpenAIMod
		} else {
			modelID = defaultMockModel
		}
	}

	absWorkspace, err := filepath.Abs(strings.TrimSpace(*workspace))
	if err != nil {
		fmt.Fprintf(stderr, "fragua run: resolve workspace: %v\n", err)
		return 1
	}

	store, err := app.openStore(*stateDir)
	if err != nil {
		fmt.Fprintf(stderr, "fragua run: %v\n", err)
		return 1
	}

	sbRunner, err := app.buildSandboxRunner(sandboxName, *limaHome, *limaInstance, *manifestPath, *factoryctlPath)
	if err != nil {
		fmt.Fprintf(stderr, "fragua run: configure sandbox: %v\n", err)
		return 1
	}

	stopCtrl, err := control.NewStopController(control.StopControllerConfig{
		Store:       store,
		LatchDir:    *stateDir,
		Sandbox:     sbRunner,
		ProcessTree: app.processTree,
		Clock:       app.now,
	})
	if err != nil {
		fmt.Fprintf(stderr, "fragua run: configure stop controller: %v\n", err)
		return 1
	}

	provider, err := app.buildRunProvider(providerName, modelID, envName, *baseURL, *taskID)
	if err != nil {
		fmt.Fprintf(stderr, "fragua run: %v\n", err)
		return 1
	}

	pricing := defaultPricingForModel(modelID)
	ledger, err := model.NewLedger(model.BudgetPolicy{
		SoftWarningUSD: model.DefaultSoftWarningUSD,
		HardCapUSD:     model.CostUSD(*maxUSD),
		CeilingUSD:     model.Phase0CeilingUSD,
	}, pricing)
	if err != nil {
		fmt.Fprintf(stderr, "fragua run: configure model ledger: %v\n", err)
		return 1
	}

	guardedClient, err := model.NewGuardedClient(provider, ledger)
	if err != nil {
		fmt.Fprintf(stderr, "fragua run: %v\n", err)
		return 1
	}

	cleanLedgerPath := strings.TrimSpace(*ledgerPath)
	collector, err := loadOrNewCollector(cleanLedgerPath)
	if err != nil {
		fmt.Fprintf(stderr, "fragua run: load telemetry ledger: %v\n", err)
		return 1
	}

	budget := worker.DefaultRunBudget()
	budget.MaxSteps = *maxSteps

	w, err := worker.New(worker.Config{
		Owner:       "cli-worker",
		Store:       store,
		Sandbox:     sbRunner,
		ModelClient: guardedClient,
		Telemetry:   collector,
		Budget:      budget,
		Clock:       app.now,
		StopGuard:   stopCtrl.GuardStep,
	})
	if err != nil {
		fmt.Fprintf(stderr, "fragua run: %v\n", err)
		return 1
	}

	pid := state.ProjectID(*project)
	tid := state.TaskID(*taskID)

	// Advance approved tasks through the explicit FSM (queued -> planning -> awaiting_plan_approval)
	// ONLY after a valid human plan approval already exists, so `task create -> plan record ->
	// approve plan -> run` works cleanly without bypassing approval or stop gates.
	if err := prepareApprovedTaskForRun(store, pid, tid); err != nil {
		fmt.Fprintf(stderr, "fragua run: %v\n", err)
		return 1
	}

	res, runErr := w.Run(context.Background(), worker.RunRequest{
		ProjectID:     pid,
		TaskID:        tid,
		WorkspaceRoot: absWorkspace,
		Model:         modelID,
		Prompt:        strings.TrimSpace(*prompt),
	})

	if cleanLedgerPath != "" {
		if saveErr := collector.SaveJSON(cleanLedgerPath); saveErr != nil {
			fmt.Fprintf(stderr, "fragua run: save telemetry ledger: %v\n", saveErr)
			if runErr == nil {
				return 1
			}
		}
	}

	if runErr != nil {
		fmt.Fprintf(stderr, "fragua run: %v\n", runErr)
		return 1
	}

	out := runCommandOutput{
		ProjectID:         res.ProjectID,
		TaskID:            res.TaskID,
		AttemptID:         res.AttemptID,
		ExecutionStatus:   res.ExecutionStatus,
		Provider:          provider.Name(),
		Model:             modelID,
		Sandbox:           sandboxName,
		Steps:             res.Steps,
		ToolCallsExecuted: res.ToolCallsExecuted,
		InputTokens:       res.InputTokens,
		OutputTokens:      res.OutputTokens,
		TotalTokens:       res.TotalTokens,
		TotalCostUSD:      res.TotalCostUSD,
		DurationMS:        res.Duration.Milliseconds(),
		FinalResponse:     res.FinalResponse,
		LedgerPath:        cleanLedgerPath,
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, out); err != nil {
			fmt.Fprintf(stderr, "fragua run: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "run %s/%s attempt=%s status=%s steps=%d tools=%d tokens=%d cost=%s\n",
		out.ProjectID, out.TaskID, out.AttemptID, out.ExecutionStatus, out.Steps, out.ToolCallsExecuted, out.TotalTokens, out.TotalCostUSD)
	if out.FinalResponse != "" {
		fmt.Fprintf(stdout, "response: %s\n", out.FinalResponse)
	}
	return 0
}

func (app *cliApp) buildRunProvider(providerName, modelID, envName, baseURL, taskID string) (model.Provider, error) {
	if app.modelProvider != nil {
		return app.modelProvider, nil
	}
	switch providerName {
	case "mock":
		return model.NewMockProvider("mock",
			model.MockStep{
				Response: model.Response{
					ID:       "run-mock-1",
					Provider: "mock",
					Model:    modelID,
					ToolCalls: []model.ToolCall{
						{
							ID:        "call-list-1",
							Name:      worker.ToolListFiles,
							Arguments: json.RawMessage(`{"path":"."}`),
						},
					},
					Usage: model.Usage{
						InputTokens:  40,
						OutputTokens: 16,
					},
					FinishReason: model.FinishToolCalls,
				},
			},
			model.MockStep{
				Response: model.Response{
					ID:       "run-mock-2",
					Provider: "mock",
					Model:    modelID,
					Content:  fmt.Sprintf("Completed bounded offline mock run for task %s.", taskID),
					Usage: model.Usage{
						InputTokens:  64,
						OutputTokens: 24,
					},
					FinishReason: model.FinishStop,
				},
			},
		), nil
	case "openai":
		apiKey := strings.TrimSpace(app.getenv(envName))
		if apiKey == "" {
			return nil, fmt.Errorf("environment variable %s is empty; set a dedicated pilot API key before calling openai", envName)
		}
		return openai.NewAdapter(openai.Config{
			BaseURL:    baseURL,
			APIKey:     apiKey,
			Model:      modelID,
			HTTPClient: app.httpClient,
		})
	default:
		return nil, fmt.Errorf("unsupported provider %q", providerName)
	}
}

func (app *cliApp) buildSandboxRunner(sandboxName, limaHome, limaInstance, manifestPath, factoryctlPath string) (sandbox.Runner, error) {
	if app.sandboxRunner != nil {
		return app.sandboxRunner, nil
	}
	switch sandboxName {
	case "mock":
		return &offlineMockSandboxRunner{}, nil
	case "lima":
		return sandbox.NewLimaRunner(sandbox.LimaRunnerConfig{
			FactoryCtlPath: factoryctlPath,
			ManifestPath:   manifestPath,
			InstanceName:   limaInstance,
			LimaHome:       limaHome,
			Executor:       app.sandboxExecutor,
		})
	default:
		return nil, fmt.Errorf("unsupported sandbox %q", sandboxName)
	}
}

type diffFileSummary struct {
	Path       string                   `json:"path"`
	Kind       publisher.FileChangeKind `json:"kind"`
	BaseSHA256 string                   `json:"base_sha256,omitempty"`
	HeadSHA256 string                   `json:"head_sha256,omitempty"`
	BaseSize   int64                    `json:"base_size"`
	HeadSize   int64                    `json:"head_size"`
	Binary     bool                     `json:"binary,omitempty"`
}

// diffCommandOutput deliberately omits raw file/patch text so CLI output stays redacted.
type diffCommandOutput struct {
	DiffSHA    string            `json:"diff_sha"`
	Added      []string          `json:"added,omitempty"`
	Modified   []string          `json:"modified,omitempty"`
	Deleted    []string          `json:"deleted,omitempty"`
	Files      []diffFileSummary `json:"files"`
	TotalBytes int64             `json:"total_bytes"`
	Artifact   state.Artifact    `json:"artifact"`
}

func (app *cliApp) runDiff(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua diff", stderr)
	baseDir := fs.String("base-dir", "", "Path to base workspace directory")
	headDir := fs.String("head-dir", "", "Path to modified head workspace directory")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	if strings.TrimSpace(*baseDir) == "" || strings.TrimSpace(*headDir) == "" {
		fmt.Fprintln(stderr, "fragua diff: --base-dir and --head-dir are required")
		return 2
	}

	pkg, err := publisher.PackageWorkspaceDiff(*baseDir, *headDir, sandbox.DefaultTransferLimits())
	if err != nil {
		fmt.Fprintf(stderr, "fragua diff: %v\n", err)
		return 1
	}

	files := make([]diffFileSummary, 0, len(pkg.Changes))
	for _, ch := range pkg.Changes {
		files = append(files, diffFileSummary{
			Path:       ch.Path,
			Kind:       ch.Kind,
			BaseSHA256: ch.BaseSHA256,
			HeadSHA256: ch.HeadSHA256,
			BaseSize:   ch.BaseSize,
			HeadSize:   ch.HeadSize,
			Binary:     ch.Binary,
		})
	}

	out := diffCommandOutput{
		DiffSHA:    pkg.DiffSHA,
		Added:      pkg.Added,
		Modified:   pkg.Modified,
		Deleted:    pkg.Deleted,
		Files:      files,
		TotalBytes: pkg.TotalBytes,
		Artifact:   pkg.Artifact,
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, out); err != nil {
			fmt.Fprintf(stderr, "fragua diff: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "diff_sha=%s files=%d total_bytes=%d artifact=%s (redacted=%t)\n",
		out.DiffSHA, len(out.Files), out.TotalBytes, out.Artifact.ID, out.Artifact.Redacted)
	for _, f := range out.Files {
		fmt.Fprintf(stdout, "  [%s] %s\n", f.Kind, f.Path)
	}
	return 0
}

type publishCommandOutput struct {
	DryRun        bool                     `json:"dry_run"`
	TargetRepo    string                   `json:"target_repo"`
	PR            publisher.PullRequestRef `json:"pr"`
	ApprovalID    state.ApprovalID         `json:"approval_id"`
	UncertainOpID string                   `json:"uncertain_op_id"`
	CIStatus      state.CIStatus           `json:"ci_status"`
	Artifact      state.Artifact           `json:"artifact"`
	CIEvidence    *publisher.CIEvidence    `json:"ci_evidence,omitempty"`
}

func (app *cliApp) runPublish(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fragua publish", stderr)
	stateDir := fs.String("state-dir", "", "Path to durable state directory")
	project := fs.String("project", "", "Project identifier")
	taskID := fs.String("task", "", "Task identifier")
	attemptID := fs.String("attempt", "", "Optional execution attempt identifier (defaults to latest)")
	repo := fs.String("repo", "", "Target GitHub repository in owner/repo format")
	repoDir := fs.String("repo-dir", ".", "Path to local git repository directory")
	remote := fs.String("remote", "origin", "Git remote name")
	baseBranch := fs.String("base", "main", "Pull request base branch")
	headBranch := fs.String("head", "", "Non-protected feature branch to push and open PR from")
	title := fs.String("title", "", "Pull request title")
	body := fs.String("body", "", "Pull request body")
	diffSHA := fs.String("diff-sha", "", "Exact approved diff SHA-256")
	headSHA := fs.String("head-sha", "", "Exact approved head commit SHA")
	diffFile := fs.String("diff-file", "", "Optional path to diff text to scan for secrets")
	tokenEnv := fs.String("token-env", "GITHUB_TOKEN", "Environment variable holding the GitHub API token")
	apiBase := fs.String("api-base", publisher.DefaultGitHubBaseURL, "GitHub REST API base URL")
	collectCI := fs.Bool("collect-ci", false, "Query independent GitHub CI checks for exact head SHA after publishing")
	dryRun := fs.Bool("dry-run", false, "Validate approvals, branch safety, and secrets without pushing or calling GitHub")
	asJSON := fs.Bool("json", false, "Emit output as JSON")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	cleanStateDir := strings.TrimSpace(*stateDir)
	cleanProject := strings.TrimSpace(*project)
	cleanTask := strings.TrimSpace(*taskID)
	cleanRepo := strings.TrimSpace(*repo)
	cleanHead := strings.TrimSpace(*headBranch)
	cleanBase := strings.TrimSpace(*baseBranch)
	cleanTitle := strings.TrimSpace(*title)
	cleanDiffSHA := strings.TrimSpace(*diffSHA)
	cleanHeadSHA := strings.TrimSpace(*headSHA)
	envName := strings.TrimSpace(*tokenEnv)

	if cleanStateDir == "" || cleanProject == "" || cleanTask == "" || cleanRepo == "" ||
		cleanHead == "" || cleanTitle == "" || cleanDiffSHA == "" || cleanHeadSHA == "" {
		fmt.Fprintln(stderr, "fragua publish: --state-dir, --project, --task, --repo, --head, --title, --diff-sha, and --head-sha are required")
		return 2
	}
	if !isValidEnvVarName(envName) {
		fmt.Fprintf(stderr, "fragua publish: invalid --token-env %q\n", *tokenEnv)
		return 2
	}

	// Refuse protected branches fail-closed BEFORE initializing git/GitHub clients.
	if err := publisher.ValidateNonProtectedHeadBranch(cleanHead); err != nil {
		fmt.Fprintf(stderr, "fragua publish: %v\n", err)
		return 1
	}

	diffPayload, err := loadPublishDiffPayload(strings.TrimSpace(*diffFile), cleanDiffSHA, cleanHeadSHA)
	if err != nil {
		fmt.Fprintf(stderr, "fragua publish: %v\n", err)
		return 1
	}

	store, err := app.openStore(cleanStateDir)
	if err != nil {
		fmt.Fprintf(stderr, "fragua publish: %v\n", err)
		return 1
	}

	var (
		pusher   publisher.GitPusher
		ghClient publisher.GitHubClient
	)
	if *dryRun {
		pusher = dryRunGitPusher{}
		ghClient = dryRunGitHubClient{headSHA: cleanHeadSHA}
	} else {
		if app.gitPusher != nil {
			pusher = app.gitPusher
		} else {
			p, err := publisher.NewOSGitPusher(publisher.OSGitPusherConfig{
				RepoDir: strings.TrimSpace(*repoDir),
				Remote:  strings.TrimSpace(*remote),
				Runner:  app.gitCommandRunner,
			})
			if err != nil {
				fmt.Fprintf(stderr, "fragua publish: configure git pusher: %v\n", err)
				return 1
			}
			pusher = p
		}

		if app.githubClient != nil {
			ghClient = app.githubClient
		} else {
			token := strings.TrimSpace(app.getenv(envName))
			if token == "" {
				fmt.Fprintf(stderr, "fragua publish: environment variable %s is empty; set a scoped GitHub token or pass --dry-run\n", envName)
				return 1
			}
			c, err := publisher.NewHTTPGitHubClient(publisher.GitHubConfig{
				BaseURL:    strings.TrimSpace(*apiBase),
				Token:      token,
				HTTPClient: app.httpClient,
			})
			if err != nil {
				fmt.Fprintf(stderr, "fragua publish: configure github client: %v\n", err)
				return 1
			}
			ghClient = c
		}
	}

	pub, err := publisher.NewPublisher(
		store,
		pusher,
		ghClient,
		publisher.WithAllowedRepos(cleanRepo),
		publisher.WithClock(app.now),
		publisher.WithActor("cli-publisher"),
	)
	if err != nil {
		fmt.Fprintf(stderr, "fragua publish: %v\n", err)
		return 1
	}

	pid := state.ProjectID(cleanProject)
	tid := state.TaskID(cleanTask)

	pubRes, err := pub.PublishAuthorizedPR(context.Background(), publisher.PublishRequest{
		ProjectID:   pid,
		TaskID:      tid,
		AttemptID:   state.AttemptID(strings.TrimSpace(*attemptID)),
		TargetRepo:  cleanRepo,
		HeadBranch:  cleanHead,
		BaseBranch:  cleanBase,
		Title:       cleanTitle,
		Body:        *body,
		DiffSHA:     cleanDiffSHA,
		HeadSHA:     cleanHeadSHA,
		DiffPayload: diffPayload,
	})
	if err != nil {
		fmt.Fprintf(stderr, "fragua publish: %v\n", err)
		return 1
	}

	out := publishCommandOutput{
		DryRun:        *dryRun,
		TargetRepo:    cleanRepo,
		PR:            pubRes.PR,
		ApprovalID:    pubRes.ApprovalID,
		UncertainOpID: pubRes.UncertainOpID,
		CIStatus:      pubRes.CIStatus,
		Artifact:      pubRes.Artifact,
	}

	if *collectCI {
		ciEv, ciErr := pub.CollectCIEvidence(context.Background(), publisher.CollectCIRequest{
			ProjectID:  pid,
			TaskID:     tid,
			TargetRepo: cleanRepo,
			HeadSHA:    cleanHeadSHA,
		})
		if ciErr != nil {
			fmt.Fprintf(stderr, "fragua publish: collect CI evidence: %v\n", ciErr)
			return 1
		}
		out.CIStatus = ciEv.CIStatus
		out.CIEvidence = &ciEv
	}

	if *asJSON {
		if err := writeJSONOutput(stdout, out); err != nil {
			fmt.Fprintf(stderr, "fragua publish: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "published %s PR #%d (%s) head=%s@%s base=%s ci=%s approval=%s dry_run=%t\n",
		out.TargetRepo, out.PR.Number, out.PR.URL, out.PR.HeadBranch, cleanHeadSHA, out.PR.BaseBranch, out.CIStatus, out.ApprovalID, out.DryRun)
	if out.CIEvidence != nil {
		fmt.Fprintf(stdout, "ci evidence: head_sha=%s status=%s checks=%d\n",
			out.CIEvidence.HeadSHA, out.CIEvidence.CIStatus, len(out.CIEvidence.Checks))
	}
	return 0
}

func loadPublishDiffPayload(diffFile, diffSHA, headSHA string) (string, error) {
	if diffFile == "" {
		return fmt.Sprintf("approved diff_sha=%s head_sha=%s", diffSHA, headSHA), nil
	}
	f, err := os.Open(diffFile)
	if err != nil {
		return "", fmt.Errorf("open diff-file: %w", err)
	}
	defer f.Close()

	maxBytes := sandbox.DefaultTransferLimits().MaxTotalBytes
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", fmt.Errorf("read diff-file: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return "", fmt.Errorf("diff-file exceeds maximum allowed size (%d bytes)", maxBytes)
	}
	if len(data) == 0 {
		return fmt.Sprintf("approved diff_sha=%s head_sha=%s", diffSHA, headSHA), nil
	}
	return string(data), nil
}

func verifyModelSecretGuardActive() bool {
	synthetic := "synthetic-preflight-" + "ghp_" + "0123456789abcdefghij0123456789"
	_, err := model.ScanRequestForSecrets(model.Request{
		Messages: []model.Message{{Role: model.RoleUser, Content: synthetic}},
	})
	return errors.Is(err, model.ErrSecretDetected)
}

func defaultPricingForModel(modelID string) model.PricingTable {
	return model.PricingTable{
		modelID: {
			InputPerMillionUSD:  0.25,
			OutputPerMillionUSD: 2.00,
		},
	}
}

func loadOrNewCollector(path string) (*telemetry.Collector, error) {
	if path == "" {
		return telemetry.NewCollector(), nil
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return telemetry.NewCollector(), nil
		}
		return nil, err
	}
	return telemetry.LoadJSON(path)
}

func ensureCollectorTask(c *telemetry.Collector, taskID string) {
	if _, ok := c.GetTask(taskID); ok {
		return
	}
	_ = c.UpsertTask(telemetry.TaskRecord{
		TaskID:         taskID,
		Category:       telemetry.CategoryFeature,
		BaselineSource: telemetry.BaselineEstimated,
	})
}

func prepareApprovedTaskForRun(store *state.FileStore, pid state.ProjectID, tid state.TaskID) error {
	task, err := store.GetTask(pid, tid)
	if err != nil {
		return err
	}
	if !task.HasValidPlanApproval() {
		return nil
	}
	if task.ExecutionStatus == state.ExecutionQueued {
		if _, err := store.TransitionExecution(pid, tid, state.ExecutionPlanning, "plan recorded for approved run", "cli-worker"); err != nil {
			return err
		}
		task.ExecutionStatus = state.ExecutionPlanning
	}
	if task.ExecutionStatus == state.ExecutionPlanning {
		if _, err := store.TransitionExecution(pid, tid, state.ExecutionAwaitingPlanApproval, "human plan approval verified before run", "cli-worker"); err != nil {
			return err
		}
	}
	return nil
}

func isValidEnvVarName(name string) bool {
	return name != "" && !strings.ContainsAny(name, " \t\r\n=")
}

func isFiniteNonNegative(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func isFinitePositive(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

// offlineMockSandboxRunner is a thread-safe deterministic sandbox.Runner for offline CLI execution.
type offlineMockSandboxRunner struct {
	mu           sync.Mutex
	activeTaskID string
}

func (m *offlineMockSandboxRunner) PrepareTask(_ context.Context, req sandbox.TaskPrepareRequest) (sandbox.PreparedTask, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeTaskID != "" {
		return sandbox.PreparedTask{}, sandbox.ErrSandboxBusy
	}
	m.activeTaskID = req.TaskID
	return sandbox.PreparedTask{TaskID: req.TaskID}, nil
}

func (m *offlineMockSandboxRunner) Exec(_ context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeTaskID == "" || m.activeTaskID != req.TaskID {
		return sandbox.ExecResult{}, sandbox.ErrTaskNotPrepared
	}
	return sandbox.ExecResult{
		Stdout:   "mock sandbox exec ok\n",
		ExitCode: 0,
		Duration: time.Millisecond,
	}, nil
}

func (m *offlineMockSandboxRunner) Stop(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activeTaskID = ""
	return nil
}

func (m *offlineMockSandboxRunner) Cleanup(_ context.Context, taskID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeTaskID == taskID || taskID == "" {
		m.activeTaskID = ""
	}
	return nil
}

type dryRunGitPusher struct{}

func (dryRunGitPusher) PushBranch(_ context.Context, req publisher.PushRequest) error {
	if err := publisher.ValidateNonProtectedHeadBranch(req.Branch); err != nil {
		return err
	}
	return publisher.ValidateCommitSHA(req.HeadSHA)
}

type dryRunGitHubClient struct {
	headSHA string
}

func (d dryRunGitHubClient) CreatePullRequest(_ context.Context, req publisher.CreatePRRequest) (publisher.PullRequestRef, error) {
	if err := publisher.ValidateNonProtectedHeadBranch(req.Head); err != nil {
		return publisher.PullRequestRef{}, err
	}
	return publisher.PullRequestRef{
		Number:     1,
		URL:        fmt.Sprintf("https://github.com/%s/%s/pull/1", req.Owner, req.Repo),
		State:      "dry-run",
		HeadBranch: req.Head,
		HeadSHA:    d.headSHA,
		BaseBranch: req.Base,
		Draft:      true,
	}, nil
}

func (dryRunGitHubClient) GetCommitChecks(_ context.Context, owner, repo, sha string) (publisher.CommitChecks, error) {
	return publisher.CommitChecks{
		Owner:      owner,
		Repo:       repo,
		HeadSHA:    sha,
		TotalCount: 0,
	}, nil
}
