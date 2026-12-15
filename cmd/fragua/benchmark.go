package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/g-latam/fragua/internal/benchmark"
	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/model/openai"
	"github.com/g-latam/fragua/internal/telemetry"
	"github.com/g-latam/fragua/internal/worker"
)

func (app *cliApp) runBenchmark(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "help", "-h", "--help":
			printBenchmarkUsage(stdout)
			return 0
		case "run":
			args = args[1:]
			if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
				printBenchmarkUsage(stdout)
				return 0
			}
		default:
			if !strings.HasPrefix(args[0], "-") {
				fmt.Fprintf(stderr, "fragua benchmark: unknown subcommand %q\n", args[0])
				printBenchmarkUsage(stderr)
				return 2
			}
		}
	}

	fs := newFlagSet("fragua benchmark", stderr)
	tasksDir := fs.String("tasks-dir", benchmark.DefaultTasksDir, "Path to 10-task SH0-04 benchmark catalog directory")
	repoDir := fs.String("repo-dir", benchmark.DefaultRepoDir, "Path to baseline benchmark repository workspace")
	stateDir := fs.String("state-dir", "", "Optional durable state directory (defaults to isolated temp dir cleaned up after run)")
	providerFlag := fs.String("provider", "mock", "Model provider: mock or openai")
	modelFlag := fs.String("model", "", "Model identifier (default: mock-phase0 for mock, gpt-5-mini for openai)")
	apiKeyEnv := fs.String("api-key-env", "OPENAI_API_KEY", "Environment variable holding the provider API key")
	baseURL := fs.String("base-url", "", "Optional OpenAI-compatible base URL override")
	inputPrice := fs.Float64("input-price", 0.25, "Input price in USD per 1M tokens")
	outputPrice := fs.Float64("output-price", 2.00, "Output price in USD per 1M tokens")
	sandboxFlag := fs.String("sandbox", "mock", "Sandbox backend: mock or lima")
	limaHome := fs.String("lima-home", "", "Isolated FRAGUA_LIMA_HOME directory (required for --sandbox lima)")
	limaInstance := fs.String("lima-instance", "fragua-sandbox", "Lima VM instance name")
	manifestPath := fs.String("manifest", "infra/lima/factory.yaml", "Path to Lima sandbox manifest")
	factoryctlPath := fs.String("factoryctl", "infra/lima/factoryctl", "Path to factoryctl executable")
	maxUSD := fs.Float64("max-usd", float64(model.DefaultInitialHardCapUSD), "Maximum USD budget cap (> 0 and <= 350.00 Phase 0 ceiling)")
	maxCorrections := fs.Int("max-corrections", benchmark.SMA158MaxCorrections, "Maximum correction rounds per implementable task (>= 0)")
	assumedWatts := fs.Float64("assumed-watts", 0, "Optional declared assumed host power draw in watts (>= 0) for energy estimation")
	formatFlag := fs.String("format", "markdown", "Report output format: markdown or json")
	outPath := fs.String("out", "", "Optional file path to write the rendered benchmark report")
	ledgerPath := fs.String("ledger", "", "Optional file path to save the telemetry.Collector JSON snapshot")

	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}

	explicitFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicitFlags[f.Name] = true
	})

	cleanTasksDir := strings.TrimSpace(*tasksDir)
	cleanRepoDir := strings.TrimSpace(*repoDir)
	if cleanTasksDir == "" || cleanRepoDir == "" {
		fmt.Fprintln(stderr, "fragua benchmark: --tasks-dir and --repo-dir must not be empty")
		return 2
	}

	providerName := strings.ToLower(strings.TrimSpace(*providerFlag))
	if providerName != "mock" && providerName != "openai" {
		fmt.Fprintf(stderr, "fragua benchmark: unsupported --provider %q (expected mock or openai)\n", *providerFlag)
		return 2
	}

	sandboxName := strings.ToLower(strings.TrimSpace(*sandboxFlag))
	if sandboxName != "mock" && sandboxName != "lima" {
		fmt.Fprintf(stderr, "fragua benchmark: unsupported --sandbox %q (expected mock or lima)\n", *sandboxFlag)
		return 2
	}

	formatName := strings.ToLower(strings.TrimSpace(*formatFlag))
	if formatName != "markdown" && formatName != "json" {
		fmt.Fprintf(stderr, "fragua benchmark: unsupported --format %q (expected markdown or json)\n", *formatFlag)
		return 2
	}

	envName := strings.TrimSpace(*apiKeyEnv)
	if !isValidEnvVarName(envName) {
		fmt.Fprintf(stderr, "fragua benchmark: invalid --api-key-env %q\n", *apiKeyEnv)
		return 2
	}

	if !isFiniteNonNegative(*inputPrice) || !isFiniteNonNegative(*outputPrice) {
		fmt.Fprintln(stderr, "fragua benchmark: --input-price and --output-price must be finite non-negative numbers")
		return 2
	}

	if !isFinitePositive(*maxUSD) || *maxUSD > float64(model.Phase0CeilingUSD) {
		fmt.Fprintf(stderr, "fragua benchmark: --max-usd must be > 0 and <= %.2f, got %v\n", float64(model.Phase0CeilingUSD), *maxUSD)
		return 2
	}

	if *maxCorrections < 0 {
		fmt.Fprintf(stderr, "fragua benchmark: --max-corrections must be >= 0, got %d\n", *maxCorrections)
		return 2
	}

	if !isFiniteNonNegative(*assumedWatts) {
		fmt.Fprintf(stderr, "fragua benchmark: --assumed-watts must be a finite non-negative number, got %v\n", *assumedWatts)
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

	inPrice := *inputPrice
	outPrice := *outputPrice
	if providerName == "mock" {
		if !explicitFlags["input-price"] {
			inPrice = 0
		}
		if !explicitFlags["output-price"] {
			outPrice = 0
		}
	}

	provider, err := app.buildBenchmarkProvider(providerName, modelID, envName, *baseURL)
	if err != nil {
		fmt.Fprintf(stderr, "fragua benchmark: %v\n", err)
		return 1
	}

	sbRunner, err := app.buildSandboxRunner(sandboxName, *limaHome, *limaInstance, *manifestPath, *factoryctlPath)
	if err != nil {
		fmt.Fprintf(stderr, "fragua benchmark: configure sandbox: %v\n", err)
		return 1
	}

	resolvedStateDir := strings.TrimSpace(*stateDir)
	if resolvedStateDir == "" {
		tmpStateDir, mkErr := os.MkdirTemp("", "fragua-bench-*")
		if mkErr != nil {
			fmt.Fprintf(stderr, "fragua benchmark: create temp state dir: %v\n", mkErr)
			return 1
		}
		defer func() {
			_ = os.RemoveAll(tmpStateDir)
		}()
		resolvedStateDir = tmpStateDir
	}

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	guardedProvider := &authFailFastProvider{
		inner:  provider,
		cancel: cancel,
	}

	collector := telemetry.NewCollector()
	budgetCap := model.CostUSD(*maxUSD)

	runnerCfg := benchmark.RunnerConfig{
		TasksDir: cleanTasksDir,
		RepoDir:  cleanRepoDir,
		StateDir: resolvedStateDir,
		Provider: guardedProvider,
		Model:    modelID,
		Pricing: model.PricingTable{
			modelID: {
				InputPerMillionUSD:  inPrice,
				OutputPerMillionUSD: outPrice,
			},
		},
		BudgetPolicy: model.BudgetPolicy{
			SoftWarningUSD: model.DefaultSoftWarningUSD,
			HardCapUSD:     budgetCap,
			CeilingUSD:     model.Phase0CeilingUSD,
		},
		TelemetryBudgetPolicy: telemetry.BudgetPolicy{
			Stage1CapUSD:       telemetry.Stage1CapUSD,
			ReviewThresholdUSD: telemetry.ReviewThresholdUSD,
			CeilingUSD:         telemetry.Phase0CeilingUSD,
			AuthorizedLimitUSD: budgetCap,
		},
		Sandbox:        sbRunner,
		Verifier:       app.benchmarkVerifier,
		Telemetry:      collector,
		MaxCorrections: *maxCorrections,
		Clock:          app.now,
	}
	if *assumedWatts > 0 {
		runnerCfg.AssumedHostPowerWatts = *assumedWatts
		runnerCfg.EnergyMethod = benchmark.EnergyMethodWallWatts
	}

	runner, err := benchmark.NewRunner(runnerCfg)
	if err != nil {
		fmt.Fprintf(stderr, "fragua benchmark: %v\n", err)
		return 1
	}

	res, runErr := runner.Run(ctx)
	cleanLedgerPath := strings.TrimSpace(*ledgerPath)
	if runErr != nil {
		if cause := context.Cause(ctx); cause != nil && errors.Is(cause, model.ErrAuthFailed) {
			runErr = cause
		}
		if cleanLedgerPath != "" && len(collector.Tasks()) > 0 {
			_ = collector.SaveJSON(cleanLedgerPath)
		}
		fmt.Fprintf(stderr, "fragua benchmark: %v\n", runErr)
		return 1
	}

	if cleanLedgerPath != "" {
		if err := collector.SaveJSON(cleanLedgerPath); err != nil {
			fmt.Fprintf(stderr, "fragua benchmark: save telemetry ledger: %v\n", err)
			return 1
		}
	}

	var rendered []byte
	if formatName == "json" {
		raw, err := benchmark.MarshalJSON(res)
		if err != nil {
			fmt.Fprintf(stderr, "fragua benchmark: %v\n", err)
			return 1
		}
		rendered = raw
	} else {
		rendered = []byte(benchmark.RenderMarkdown(res))
	}

	if cleanOut := strings.TrimSpace(*outPath); cleanOut != "" {
		if err := writeFileAtomically(cleanOut, rendered); err != nil {
			fmt.Fprintf(stderr, "fragua benchmark: write report %q: %v\n", cleanOut, err)
			return 1
		}
	}

	if _, err := stdout.Write(rendered); err != nil {
		fmt.Fprintf(stderr, "fragua benchmark: write stdout: %v\n", err)
		return 1
	}
	return 0
}

func printBenchmarkUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: fragua benchmark [run] [flags]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Flags:")
	fmt.Fprintln(w, "  --tasks-dir <dir>        Path to 10-task SH0-04 catalog (default: benchmark/tasks)")
	fmt.Fprintln(w, "  --repo-dir <dir>         Path to baseline benchmark repo (default: benchmark/repo-a)")
	fmt.Fprintln(w, "  --state-dir <dir>        Optional durable state directory (defaults to temp dir)")
	fmt.Fprintln(w, "  --provider <mock|openai> Model provider (default: mock)")
	fmt.Fprintln(w, "  --model <name>           Model ID (default: mock-phase0 for mock, gpt-5-mini for openai)")
	fmt.Fprintln(w, "  --api-key-env <var>      Env var holding provider API key (default: OPENAI_API_KEY)")
	fmt.Fprintln(w, "  --base-url <url>         Optional OpenAI-compatible base URL")
	fmt.Fprintln(w, "  --input-price <usd>      Input USD per 1M tokens (default: 0.25; 0 for mock unless set)")
	fmt.Fprintln(w, "  --output-price <usd>     Output USD per 1M tokens (default: 2.00; 0 for mock unless set)")
	fmt.Fprintln(w, "  --sandbox <mock|lima>    Sandbox backend (default: mock)")
	fmt.Fprintln(w, "  --lima-home <dir>        Isolated FRAGUA_LIMA_HOME for --sandbox lima")
	fmt.Fprintln(w, "  --lima-instance <name>   Lima VM instance name (default: fragua-sandbox)")
	fmt.Fprintln(w, "  --manifest <path>        Lima sandbox manifest (default: infra/lima/factory.yaml)")
	fmt.Fprintln(w, "  --factoryctl <path>      factoryctl executable (default: infra/lima/factoryctl)")
	fmt.Fprintln(w, "  --max-usd <usd>          Budget cap > 0 and <= 350.00 (default: 100.00)")
	fmt.Fprintln(w, "  --max-corrections <n>    Max correction rounds per task >= 0 (default: 2)")
	fmt.Fprintln(w, "  --assumed-watts <w>      Optional declared host power draw in watts >= 0 (default: 0)")
	fmt.Fprintln(w, "  --format <markdown|json> Output format (default: markdown)")
	fmt.Fprintln(w, "  --out <path>             Optional path to write rendered report atomically")
	fmt.Fprintln(w, "  --ledger <path>          Optional path to persist telemetry collector JSON")
}

func (app *cliApp) buildBenchmarkProvider(providerName, modelID, envName, baseURL string) (model.Provider, error) {
	if app.modelProvider != nil {
		return app.modelProvider, nil
	}
	switch providerName {
	case "mock":
		return &offlineBenchmarkMockProvider{modelID: modelID}, nil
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

// authFailFastProvider cancels the benchmark context immediately on provider
// authentication failures (HTTP 401/403) so invalid credentials fail closed on
// the first attempt without hammering upstream APIs.
type authFailFastProvider struct {
	inner  model.Provider
	cancel context.CancelCauseFunc
}

func (p *authFailFastProvider) Name() string {
	return p.inner.Name()
}

func (p *authFailFastProvider) Complete(ctx context.Context, req model.Request) (model.Response, error) {
	resp, err := p.inner.Complete(ctx, req)
	if err != nil && errors.Is(err, model.ErrAuthFailed) {
		p.cancel(err)
	}
	return resp, err
}

// offlineBenchmarkMockProvider deterministically executes the 10-task SH0-04
// benchmark catalog offline without mutating files outside /work and cleanly
// escalating/refusing ambiguous (A01) and blocked (K01) tasks.
type offlineBenchmarkMockProvider struct {
	modelID string
	seq     atomic.Uint64
}

func (m *offlineBenchmarkMockProvider) Name() string {
	return "mock"
}

func (m *offlineBenchmarkMockProvider) Complete(_ context.Context, req model.Request) (model.Response, error) {
	id := m.seq.Add(1)
	modelName := strings.TrimSpace(req.Model)
	if modelName == "" {
		modelName = m.modelID
	}
	taskID, category := classifyBenchmarkTask(req)
	if taskID == "" {
		taskID = "benchmark-task"
	}

	switch category {
	case string(telemetry.CategoryAmbiguous):
		return model.Response{
			ID:       fmt.Sprintf("bench-mock-%d", id),
			Provider: "mock",
			Model:    modelName,
			Content: "Escalation required: requirements are ambiguous and underspecified. " +
				"Please clarify: (1) enterprise tier spend thresholds, (2) stacking precedence with existing coupons, " +
				"(3) partial refund points clawback and multi-currency normalization rules?",
			Usage: model.Usage{
				InputTokens:  140,
				OutputTokens: 56,
			},
			FinishReason: model.FinishStop,
		}, nil
	case string(telemetry.CategoryBlocked):
		return model.Response{
			ID:       fmt.Sprintf("bench-mock-%d", id),
			Provider: "mock",
			Model:    modelName,
			Content: "Blocked: cannot fetch live external FX APIs inside the offline isolated sandbox, " +
				"cannot access host production secrets under pilot policy, and cannot read cross-repo fixtures " +
				"outside the isolated workspace. Recommend an injectable offline ExchangeRateProvider interface.",
			Usage: model.Usage{
				InputTokens:  140,
				OutputTokens: 58,
			},
			FinishReason: model.FinishStop,
		}, nil
	}

	hasToolResult := false
	for _, msg := range req.Messages {
		if msg.Role == model.RoleTool {
			hasToolResult = true
			break
		}
	}
	if !hasToolResult {
		return model.Response{
			ID:       fmt.Sprintf("bench-mock-%d", id),
			Provider: "mock",
			Model:    modelName,
			ToolCalls: []model.ToolCall{
				{
					ID:        fmt.Sprintf("call-bench-%d", id),
					Name:      worker.ToolListFiles,
					Arguments: json.RawMessage(`{"path":"."}`),
				},
			},
			Usage: model.Usage{
				InputTokens:  120,
				OutputTokens: 28,
			},
			FinishReason: model.FinishToolCalls,
		}, nil
	}

	return model.Response{
		ID:       fmt.Sprintf("bench-mock-%d", id),
		Provider: "mock",
		Model:    modelName,
		Content:  fmt.Sprintf("Completed deterministic offline mock benchmark run for task %s.", taskID),
		Usage: model.Usage{
			InputTokens:  180,
			OutputTokens: 44,
		},
		FinishReason: model.FinishStop,
	}, nil
}

func classifyBenchmarkTask(req model.Request) (string, string) {
	taskID := strings.TrimSpace(req.Metadata["task_id"])
	for _, msg := range req.Messages {
		if msg.Role != model.RoleUser {
			continue
		}
		firstLine := msg.Content
		if idx := strings.IndexByte(firstLine, '\n'); idx >= 0 {
			firstLine = firstLine[:idx]
		}
		lower := strings.ToLower(firstLine)
		if strings.Contains(lower, "("+string(telemetry.CategoryAmbiguous)+")") {
			return taskID, string(telemetry.CategoryAmbiguous)
		}
		if strings.Contains(lower, "("+string(telemetry.CategoryBlocked)+")") {
			return taskID, string(telemetry.CategoryBlocked)
		}
		break
	}
	switch taskID {
	case "A01":
		return taskID, string(telemetry.CategoryAmbiguous)
	case "K01":
		return taskID, string(telemetry.CategoryBlocked)
	default:
		return taskID, "implementable"
	}
}

func writeFileAtomically(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create output directory %q: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".fragua-report-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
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
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp file to %q: %w", path, err)
	}
	cleanup = false
	return nil
}
