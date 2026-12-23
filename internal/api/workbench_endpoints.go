package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/g-latam/fragua/internal/benchmark"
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
	defaultMockModel       = "mock-phase0"
	defaultOpenAIModel     = "gpt-5-mini"
	defaultSmokeBudgetUSD  = 0.05
	maxSmokeBudgetUSD      = 1.00
	defaultRunBudgetUSD    = 1.00
	maxRunBudgetUSD        = 100.0
	defaultRunMaxSteps     = 12
	defaultInputPriceUSD   = 0.25
	defaultOutputPriceUSD  = 2.00
	defaultLimaInstance    = "fragua-sandbox"
	maxDiffPatchPreviewCap = 128 * 1024
)

// ModelProviderRequest supplies validated parameters to ServerConfig.ModelProviderFactory.
type ModelProviderRequest struct {
	Purpose  string // "smoke", "run", or "benchmark"
	Provider string // "mock" or "openai"
	Model    string
	APIKey   string
	BaseURL  string
	TaskID   string
}

// SandboxRunnerRequest supplies validated parameters to ServerConfig.SandboxRunnerFactory.
type SandboxRunnerRequest struct {
	Sandbox        string // "mock" or "lima"
	LimaHome       string
	LimaInstance   string
	ManifestPath   string
	FactoryCtlPath string
}

// GitPusherRequest supplies validated parameters to ServerConfig.GitPusherFactory.
type GitPusherRequest struct {
	RepoDir string
	Remote  string
	DryRun  bool
}

// GitHubClientRequest supplies validated parameters to ServerConfig.GitHubClientFactory.
type GitHubClientRequest struct {
	BaseURL string
	Token   string
	HeadSHA string
	DryRun  bool
}

// ModelSmokeRequest is the strict JSON request for POST /api/v1/model/smoke.
type ModelSmokeRequest struct {
	Provider    string   `json:"provider,omitempty"`
	Model       string   `json:"model,omitempty"`
	Prompt      string   `json:"prompt,omitempty"`
	APIKeyEnv   string   `json:"api_key_env,omitempty"`
	BaseURL     string   `json:"base_url,omitempty"`
	InputPrice  *float64 `json:"input_price,omitempty"`
	OutputPrice *float64 `json:"output_price,omitempty"`
	MaxUSD      *float64 `json:"max_usd,omitempty"`
}

// ModelSmokeLedgerStatus reports bounded ledger accounting for a model smoke call.
type ModelSmokeLedgerStatus struct {
	TotalCalls      int           `json:"total_calls"`
	SuccessfulCalls int           `json:"successful_calls"`
	FailedCalls     int           `json:"failed_calls"`
	TotalCostUSD    model.CostUSD `json:"total_cost_usd"`
	RemainingUSD    model.CostUSD `json:"remaining_usd"`
	HardCapUSD      model.CostUSD `json:"hard_cap_usd"`
}

// ModelSmokeResponse is returned by POST /api/v1/model/smoke.
type ModelSmokeResponse struct {
	OK                  bool                   `json:"ok"`
	Provider            string                 `json:"provider"`
	Model               string                 `json:"model"`
	FinishReason        model.FinishReason     `json:"finish_reason"`
	ToolCalls           []model.ToolCall       `json:"tool_calls"`
	Usage               model.Usage            `json:"usage"`
	InputTokens         int                    `json:"input_tokens"`
	OutputTokens        int                    `json:"output_tokens"`
	TotalTokens         int                    `json:"total_tokens"`
	CostUSD             model.CostUSD          `json:"cost_usd"`
	SecretGuardVerified bool                   `json:"secret_guard_verified"`
	Ledger              ModelSmokeLedgerStatus `json:"ledger"`
}

// DiffRequest is the strict JSON request for POST /api/v1/diff.
type DiffRequest struct {
	BaseDir    string          `json:"base_dir"`
	HeadDir    string          `json:"head_dir"`
	ProjectID  state.ProjectID `json:"project_id,omitempty"`
	TaskID     state.TaskID    `json:"task_id,omitempty"`
	HeadSHA    string          `json:"head_sha,omitempty"`
	BindToTask bool            `json:"bind_to_task,omitempty"`
}

// DiffFileEntry describes one file difference in POST /api/v1/diff responses.
type DiffFileEntry struct {
	Path      string `json:"path"`
	Status    string `json:"status"`
	Binary    bool   `json:"binary"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

// DiffArtifactSummary exposes redacted workspace diff artifact metadata.
type DiffArtifactSummary struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	Redacted  bool   `json:"redacted"`
}

// DiffResponse is returned by POST /api/v1/diff.
type DiffResponse struct {
	DiffSHA     string              `json:"diff_sha"`
	HeadSHA     string              `json:"head_sha,omitempty"`
	BoundToTask bool                `json:"bound_to_task,omitempty"`
	TotalBytes  int64               `json:"total_bytes"`
	Files       []DiffFileEntry     `json:"files"`
	Patch       string              `json:"patch"`
	Artifact    DiffArtifactSummary `json:"artifact"`
}

// RunTaskRequest is the strict JSON request for POST /api/v1/projects/{projectID}/tasks/{taskID}/run.
type RunTaskRequest struct {
	Workspace    string   `json:"workspace"`
	Prompt       string   `json:"prompt,omitempty"`
	Provider     string   `json:"provider,omitempty"`
	Model        string   `json:"model,omitempty"`
	APIKeyEnv    string   `json:"api_key_env,omitempty"`
	BaseURL      string   `json:"base_url,omitempty"`
	Sandbox      string   `json:"sandbox,omitempty"`
	LimaHome     string   `json:"lima_home,omitempty"`
	LimaInstance string   `json:"lima_instance,omitempty"`
	MaxSteps     *int     `json:"max_steps,omitempty"`
	MaxUSD       *float64 `json:"max_usd,omitempty"`
}

// RunTaskResponse is returned by POST /api/v1/projects/{projectID}/tasks/{taskID}/run.
type RunTaskResponse struct {
	ProjectID       state.ProjectID       `json:"project_id"`
	TaskID          state.TaskID          `json:"task_id"`
	AttemptID       state.AttemptID       `json:"attempt_id"`
	ExecutionStatus state.ExecutionStatus `json:"execution_status"`
	Steps           int                   `json:"steps"`
	TotalTokens     int                   `json:"total_tokens"`
	CostUSD         model.CostUSD         `json:"cost_usd"`
	Summary         string                `json:"summary"`
	DiffSHA         string                `json:"diff_sha,omitempty"`
	HeadSHA         string                `json:"head_sha,omitempty"`
}

// PublishTaskRequest is the strict JSON request for POST /api/v1/projects/{projectID}/tasks/{taskID}/publish.
type PublishTaskRequest struct {
	AttemptID state.AttemptID `json:"attempt_id,omitempty"`
	Repo      string          `json:"repo"`
	RepoDir   string          `json:"repo_dir,omitempty"`
	Remote    string          `json:"remote,omitempty"`
	Base      string          `json:"base,omitempty"`
	Head      string          `json:"head"`
	Title     string          `json:"title"`
	Body      string          `json:"body,omitempty"`
	DiffSHA   string          `json:"diff_sha"`
	HeadSHA   string          `json:"head_sha"`
	TokenEnv  string          `json:"token_env,omitempty"`
	DryRun    *bool           `json:"dry_run,omitempty"`
	CollectCI bool            `json:"collect_ci,omitempty"`
}

// PublishTaskResponse is returned by POST /api/v1/projects/{projectID}/tasks/{taskID}/publish.
type PublishTaskResponse struct {
	ProjectID state.ProjectID      `json:"project_id"`
	TaskID    state.TaskID         `json:"task_id"`
	AttemptID state.AttemptID      `json:"attempt_id"`
	Repo      string               `json:"repo"`
	Base      string               `json:"base"`
	Head      string               `json:"head"`
	Branch    string               `json:"branch"`
	PRNumber  int                  `json:"pr_number"`
	PRURL     string               `json:"pr_url"`
	DiffSHA   string               `json:"diff_sha"`
	HeadSHA   string               `json:"head_sha"`
	DryRun    bool                 `json:"dry_run"`
	CIStatus  state.CIStatus       `json:"ci_status"`
	CIChecks  []publisher.CheckRun `json:"ci_checks,omitempty"`
}

// BenchmarkRunRequest is the strict JSON request for POST /api/v1/benchmark/run.
type BenchmarkRunRequest struct {
	ProjectID      state.ProjectID `json:"project_id,omitempty"`
	TasksDir       string          `json:"tasks_dir,omitempty"`
	RepoDir        string          `json:"repo_dir,omitempty"`
	Provider       string          `json:"provider,omitempty"`
	Model          string          `json:"model,omitempty"`
	APIKeyEnv      string          `json:"api_key_env,omitempty"`
	BaseURL        string          `json:"base_url,omitempty"`
	Sandbox        string          `json:"sandbox,omitempty"`
	LimaHome       string          `json:"lima_home,omitempty"`
	LimaInstance   string          `json:"lima_instance,omitempty"`
	MaxUSD         *float64        `json:"max_usd,omitempty"`
	MaxCorrections *int            `json:"max_corrections,omitempty"`
	AssumedWatts   *float64        `json:"assumed_watts,omitempty"`
}

// BenchmarkRunResponse is returned by POST /api/v1/benchmark/run.
type BenchmarkRunResponse struct {
	Result   benchmark.BenchmarkResult `json:"result"`
	Markdown string                    `json:"markdown"`
}

func (s *Server) getTelemetry() *telemetry.Collector {
	s.telemetryMu.RLock()
	defer s.telemetryMu.RUnlock()
	return s.telemetry
}

func (s *Server) getTelemetryState() (*telemetry.Collector, bool) {
	s.telemetryMu.RLock()
	defer s.telemetryMu.RUnlock()
	return s.telemetry, s.telemetryBenchmarkComplete
}

func (s *Server) setTelemetry(col *telemetry.Collector, benchmarkComplete bool) {
	s.telemetryMu.Lock()
	defer s.telemetryMu.Unlock()
	s.telemetry = col
	s.telemetryBenchmarkComplete = benchmarkComplete
}

func (s *Server) handleModelSmoke(w http.ResponseWriter, r *http.Request) {
	var req ModelSmokeRequest
	if !s.decodeOptionalStrictJSON(w, r, &req) {
		return
	}

	providerName := strings.ToLower(strings.TrimSpace(req.Provider))
	if providerName == "" {
		providerName = "mock"
	}
	if providerName != "mock" && providerName != "openai" {
		writeJSONError(w, http.StatusBadRequest, "invalid_provider", fmt.Sprintf("unsupported provider %q (expected mock or openai)", req.Provider))
		return
	}

	envName := strings.TrimSpace(req.APIKeyEnv)
	if envName == "" {
		envName = "OPENAI_API_KEY"
	}
	if !isValidEnvVarName(envName) {
		writeJSONError(w, http.StatusBadRequest, "invalid_api_key_env", fmt.Sprintf("invalid api_key_env %q", req.APIKeyEnv))
		return
	}

	inPrice := defaultInputPriceUSD
	outPrice := defaultOutputPriceUSD
	if providerName == "mock" {
		inPrice = 0
		outPrice = 0
	}
	if req.InputPrice != nil {
		inPrice = *req.InputPrice
	}
	if req.OutputPrice != nil {
		outPrice = *req.OutputPrice
	}
	if !isFiniteNonNegative(inPrice) || !isFiniteNonNegative(outPrice) {
		writeJSONError(w, http.StatusBadRequest, "invalid_pricing", "input_price and output_price must be finite non-negative numbers")
		return
	}

	maxUSD := defaultSmokeBudgetUSD
	if req.MaxUSD != nil {
		maxUSD = *req.MaxUSD
	}
	if !isFinitePositive(maxUSD) || maxUSD > maxSmokeBudgetUSD {
		writeJSONError(w, http.StatusBadRequest, "invalid_budget", fmt.Sprintf("max_usd must be > 0 and <= %.2f", maxSmokeBudgetUSD))
		return
	}

	modelID := resolveModelID(providerName, req.Model)

	var apiKey string
	if providerName == "openai" {
		apiKey = strings.TrimSpace(s.getenv(envName))
		if apiKey == "" {
			writeJSONError(w, http.StatusBadRequest, "missing_api_key", fmt.Sprintf("environment variable %s is empty; set a dedicated pilot API key before calling openai", envName))
			return
		}
	}

	secretGuardVerified := verifyModelSecretGuardActive()
	if !secretGuardVerified {
		writeJSONError(w, http.StatusInternalServerError, "secret_guard_failed", "pre-flight secret guard self-check failed")
		return
	}

	pricing := model.PricingTable{
		modelID: {
			InputPerMillionUSD:  inPrice,
			OutputPerMillionUSD: outPrice,
		},
	}
	ledger, err := model.NewLedger(model.BudgetPolicy{
		SoftWarningUSD: model.CostUSD(maxUSD),
		HardCapUSD:     model.CostUSD(maxUSD),
		CeilingUSD:     model.Phase0CeilingUSD,
	}, pricing)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_budget", sanitizeSecretMessage(err.Error(), apiKey))
		return
	}

	provider, err := s.buildModelProvider(ModelProviderRequest{
		Purpose:  "smoke",
		Provider: providerName,
		Model:    modelID,
		APIKey:   apiKey,
		BaseURL:  strings.TrimSpace(req.BaseURL),
	})
	if err != nil {
		writeModelProviderBuildError(w, err, apiKey)
		return
	}

	client, err := model.NewGuardedClient(provider, ledger)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "model_client_error", sanitizeSecretMessage(err.Error(), apiKey))
		return
	}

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

	resp, callErr := client.Complete(r.Context(), smokeReq)
	snap := ledger.Snapshot()

	if col := s.getTelemetry(); col != nil {
		const smokeTaskID = "model-smoke"
		ensureCollectorTask(col, smokeTaskID)
		if callErr != nil {
			_ = col.RecordModelCall(smokeTaskID, snap.TotalInputTokens, snap.TotalOutputTokens, snap.TotalCostUSD, false)
			_ = col.RecordAttempt(smokeTaskID, false)
		} else {
			_ = col.RecordModelCall(smokeTaskID, resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Cost, true)
			_ = col.RecordAttempt(smokeTaskID, true)
		}
	}

	if callErr != nil {
		writeModelError(w, callErr, apiKey)
		return
	}

	toolCalls := resp.ToolCalls
	if toolCalls == nil {
		toolCalls = []model.ToolCall{}
	}

	writeJSON(w, http.StatusOK, ModelSmokeResponse{
		OK:                  true,
		Provider:            resp.Provider,
		Model:               resp.Model,
		FinishReason:        resp.FinishReason,
		ToolCalls:           toolCalls,
		Usage:               resp.Usage,
		InputTokens:         resp.Usage.InputTokens,
		OutputTokens:        resp.Usage.OutputTokens,
		TotalTokens:         resp.Usage.TotalTokens(),
		CostUSD:             resp.Cost,
		SecretGuardVerified: secretGuardVerified,
		Ledger: ModelSmokeLedgerStatus{
			TotalCalls:      snap.TotalCalls,
			SuccessfulCalls: snap.SuccessfulCalls,
			FailedCalls:     snap.FailedCalls,
			TotalCostUSD:    snap.TotalCostUSD,
			RemainingUSD:    snap.RemainingUSD,
			HardCapUSD:      snap.HardCapUSD,
		},
	})
}

func (s *Server) handleDiff(w http.ResponseWriter, r *http.Request) {
	var req DiffRequest
	if !s.decodeStrictJSON(w, r, &req) {
		return
	}

	baseDir := strings.TrimSpace(req.BaseDir)
	headDir := strings.TrimSpace(req.HeadDir)
	if baseDir == "" || headDir == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_diff_request", "both non-empty base_dir and head_dir are required")
		return
	}
	if strings.ContainsRune(baseDir, 0) || strings.ContainsRune(headDir, 0) {
		writeJSONError(w, http.StatusBadRequest, "invalid_diff_request", "directory paths must not contain NUL bytes")
		return
	}

	if req.BindToTask {
		if req.ProjectID == "" || req.TaskID == "" {
			writeJSONError(w, http.StatusBadRequest, "invalid_diff_request", "project_id and task_id are required when bind_to_task is true")
			return
		}
		if err := req.ProjectID.Validate(); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_identifier", err.Error())
			return
		}
		if err := req.TaskID.Validate(); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_identifier", err.Error())
			return
		}
		if cleanHead := strings.TrimSpace(req.HeadSHA); cleanHead != "" {
			if err := publisher.ValidateCommitSHA(cleanHead); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid_head_sha", err.Error())
				return
			}
		}
		if _, err := s.store.GetTask(req.ProjectID, req.TaskID); err != nil {
			writeStoreError(w, err)
			return
		}
	}

	pkg, err := publisher.PackageWorkspaceDiff(baseDir, headDir, sandbox.DefaultTransferLimits())
	if err != nil {
		if errors.Is(err, publisher.ErrSecretInDiff) {
			writeJSONError(w, http.StatusUnprocessableEntity, "secret_in_diff", err.Error())
			return
		}
		var pathErr *os.PathError
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, sandbox.ErrTransferRejected) || errors.As(err, &pathErr) {
			writeJSONError(w, http.StatusBadRequest, "invalid_diff_path", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "diff_error", err.Error())
		return
	}

	resolvedHeadSHA := resolveDiffHeadSHA(r.Context(), headDir, strings.TrimSpace(req.HeadSHA), pkg.DiffSHA)
	boundToTask := false
	if req.BindToTask {
		actor := ActorFromContext(r.Context())
		if actor == "" {
			actor = "api-diff"
		}
		if _, err := s.store.UpdateTaskSHAs(req.ProjectID, req.TaskID, "", pkg.DiffSHA, resolvedHeadSHA, actor); err != nil {
			writeStoreError(w, err)
			return
		}
		art := pkg.Artifact
		if art.Path == "" {
			art.Path = filepath.Join(headDir, string(art.ID)+".diff")
		}
		if _, err := s.store.AttachArtifact(req.ProjectID, req.TaskID, art, actor); err != nil && !errors.Is(err, state.ErrDuplicateRecord) {
			writeStoreError(w, err)
			return
		}
		boundToTask = true
	}

	files := make([]DiffFileEntry, 0, len(pkg.Changes))
	for _, ch := range pkg.Changes {
		additions, deletions := countDiffLines(ch.UnifiedDiff, ch.Binary)
		files = append(files, DiffFileEntry{
			Path:      ch.Path,
			Status:    string(ch.Kind),
			Binary:    ch.Binary,
			Additions: additions,
			Deletions: deletions,
		})
	}

	patchPreview := capPatchPreview(pkg.Patch, maxDiffPatchPreviewCap)

	writeJSON(w, http.StatusOK, DiffResponse{
		DiffSHA:     pkg.DiffSHA,
		HeadSHA:     resolvedHeadSHA,
		BoundToTask: boundToTask,
		TotalBytes:  pkg.Artifact.SizeBytes,
		Files:       files,
		Patch:       patchPreview,
		Artifact: DiffArtifactSummary{
			Name:      string(pkg.Artifact.ID),
			Kind:      pkg.Artifact.Kind,
			SHA256:    pkg.Artifact.SHA256,
			SizeBytes: pkg.Artifact.SizeBytes,
			Redacted:  pkg.Artifact.Redacted,
		},
	})
}

func resolveDiffHeadSHA(ctx context.Context, headDir, requestedHeadSHA, diffSHA string) string {
	if requestedHeadSHA != "" {
		return requestedHeadSHA
	}
	if headDir != "" {
		cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(cmdCtx, "git", "-C", headDir, "rev-parse", "HEAD").Output()
		if err == nil {
			candidate := strings.TrimSpace(string(out))
			if publisher.ValidateCommitSHA(candidate) == nil {
				return candidate
			}
		}
	}
	// Deterministic 40-hex commit-shaped fallback for non-git isolated directories.
	if len(diffSHA) >= 40 {
		candidate := strings.ToLower(diffSHA[:40])
		if publisher.ValidateCommitSHA(candidate) == nil {
			return candidate
		}
	}
	return ""
}

func (s *Server) handleRunTask(w http.ResponseWriter, r *http.Request) {
	projectID, taskID, ok := parseProjectAndTaskID(w, r)
	if !ok {
		return
	}
	var req RunTaskRequest
	if !s.decodeStrictJSON(w, r, &req) {
		return
	}

	workspace := strings.TrimSpace(req.Workspace)
	if workspace == "" || strings.ContainsRune(workspace, 0) {
		writeJSONError(w, http.StatusBadRequest, "invalid_workspace", "workspace directory is required")
		return
	}
	absWorkspace, err := filepath.Abs(workspace)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_workspace", fmt.Sprintf("resolve workspace: %v", err))
		return
	}
	wsInfo, err := os.Stat(absWorkspace)
	if err != nil || !wsInfo.IsDir() {
		writeJSONError(w, http.StatusBadRequest, "invalid_workspace", "workspace must be an existing directory")
		return
	}

	providerName := strings.ToLower(strings.TrimSpace(req.Provider))
	if providerName == "" {
		providerName = "mock"
	}
	if providerName != "mock" && providerName != "openai" {
		writeJSONError(w, http.StatusBadRequest, "invalid_provider", fmt.Sprintf("unsupported provider %q (expected mock or openai)", req.Provider))
		return
	}

	sandboxName := strings.ToLower(strings.TrimSpace(req.Sandbox))
	if sandboxName == "" {
		sandboxName = "mock"
	}
	if sandboxName != "mock" && sandboxName != "lima" {
		writeJSONError(w, http.StatusBadRequest, "invalid_sandbox", fmt.Sprintf("unsupported sandbox %q (expected mock or lima)", req.Sandbox))
		return
	}

	envName := strings.TrimSpace(req.APIKeyEnv)
	if envName == "" {
		envName = "OPENAI_API_KEY"
	}
	if !isValidEnvVarName(envName) {
		writeJSONError(w, http.StatusBadRequest, "invalid_api_key_env", fmt.Sprintf("invalid api_key_env %q", req.APIKeyEnv))
		return
	}

	maxSteps := defaultRunMaxSteps
	if req.MaxSteps != nil {
		maxSteps = *req.MaxSteps
	}
	if maxSteps <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_max_steps", "max_steps must be > 0")
		return
	}

	maxUSD := defaultRunBudgetUSD
	if req.MaxUSD != nil {
		maxUSD = *req.MaxUSD
	}
	if !isFinitePositive(maxUSD) || maxUSD > maxRunBudgetUSD {
		writeJSONError(w, http.StatusBadRequest, "invalid_budget", fmt.Sprintf("max_usd must be > 0 and <= %.2f", maxRunBudgetUSD))
		return
	}

	var apiKey string
	if providerName == "openai" {
		apiKey = strings.TrimSpace(s.getenv(envName))
		if apiKey == "" {
			writeJSONError(w, http.StatusBadRequest, "missing_api_key", fmt.Sprintf("environment variable %s is empty; set a dedicated pilot API key before calling openai", envName))
			return
		}
	}

	task, err := s.store.GetTask(projectID, taskID)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		prompt = buildDefaultTaskPrompt(task)
	}

	modelID := resolveModelID(providerName, req.Model)

	provider, err := s.buildModelProvider(ModelProviderRequest{
		Purpose:  "run",
		Provider: providerName,
		Model:    modelID,
		APIKey:   apiKey,
		BaseURL:  strings.TrimSpace(req.BaseURL),
		TaskID:   string(taskID),
	})
	if err != nil {
		writeModelProviderBuildError(w, err, apiKey)
		return
	}

	sbRunner, err := s.buildSandboxRunner(SandboxRunnerRequest{
		Sandbox:        sandboxName,
		LimaHome:       strings.TrimSpace(req.LimaHome),
		LimaInstance:   resolveLimaInstance(req.LimaInstance),
		ManifestPath:   s.manifestPath,
		FactoryCtlPath: s.factoryCtlPath,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "sandbox_config_error", err.Error())
		return
	}

	runInPrice, runOutPrice := defaultInputPriceUSD, defaultOutputPriceUSD
	if providerName == "mock" {
		runInPrice, runOutPrice = 0, 0
	}
	pricing := model.PricingTable{
		modelID: {
			InputPerMillionUSD:  runInPrice,
			OutputPerMillionUSD: runOutPrice,
		},
	}
	ledger, err := model.NewLedger(model.BudgetPolicy{
		SoftWarningUSD: model.DefaultSoftWarningUSD,
		HardCapUSD:     model.CostUSD(maxUSD),
		CeilingUSD:     model.Phase0CeilingUSD,
	}, pricing)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_budget", sanitizeSecretMessage(err.Error(), apiKey))
		return
	}

	guardedClient, err := model.NewGuardedClient(provider, ledger)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "model_client_error", sanitizeSecretMessage(err.Error(), apiKey))
		return
	}

	var stopGuard func(state.ProjectID, state.TaskID) error
	if s.stopController != nil {
		stopGuard = s.stopController.GuardStep
	}

	budget := worker.DefaultRunBudget()
	budget.MaxSteps = maxSteps

	owner := "api-worker"
	if actor := ActorFromContext(r.Context()); actor != "" {
		owner = "api-worker:" + actor
	}

	wkr, err := worker.New(worker.Config{
		Owner:       owner,
		Store:       s.store,
		Sandbox:     sbRunner,
		ModelClient: guardedClient,
		Telemetry:   s.getTelemetry(),
		Budget:      budget,
		Clock:       s.clock,
		StopGuard:   stopGuard,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "worker_init_error", err.Error())
		return
	}

	// Only advance queued/planning tasks when a valid human plan approval already exists.
	if err := prepareApprovedTaskForRun(s.store, projectID, taskID, owner); err != nil {
		writeStoreError(w, err)
		return
	}

	res, runErr := wkr.Run(r.Context(), worker.RunRequest{
		ProjectID:     projectID,
		TaskID:        taskID,
		WorkspaceRoot: absWorkspace,
		Model:         modelID,
		Prompt:        prompt,
	})
	if runErr != nil {
		writeWorkerRunError(w, runErr, apiKey)
		return
	}

	updatedTask, _ := s.store.GetTask(projectID, taskID)

	writeJSON(w, http.StatusOK, RunTaskResponse{
		ProjectID:       res.ProjectID,
		TaskID:          res.TaskID,
		AttemptID:       res.AttemptID,
		ExecutionStatus: res.ExecutionStatus,
		Steps:           res.Steps,
		TotalTokens:     res.TotalTokens,
		CostUSD:         res.TotalCostUSD,
		Summary:         res.FinalResponse,
		DiffSHA:         updatedTask.DiffSHA,
		HeadSHA:         updatedTask.HeadSHA,
	})
}

func (s *Server) handlePublishTask(w http.ResponseWriter, r *http.Request) {
	projectID, taskID, ok := parseProjectAndTaskID(w, r)
	if !ok {
		return
	}
	var req PublishTaskRequest
	if !s.decodeStrictJSON(w, r, &req) {
		return
	}

	cleanRepo := strings.TrimSpace(req.Repo)
	cleanHead := strings.TrimSpace(req.Head)
	cleanBase := strings.TrimSpace(req.Base)
	if cleanBase == "" {
		cleanBase = "main"
	}
	cleanRemote := strings.TrimSpace(req.Remote)
	if cleanRemote == "" {
		cleanRemote = "origin"
	}
	cleanRepoDir := strings.TrimSpace(req.RepoDir)
	if cleanRepoDir == "" {
		cleanRepoDir = "."
	}
	cleanTitle := strings.TrimSpace(req.Title)
	cleanDiffSHA := strings.TrimSpace(req.DiffSHA)
	cleanHeadSHA := strings.TrimSpace(req.HeadSHA)
	tokenEnv := strings.TrimSpace(req.TokenEnv)
	if tokenEnv == "" {
		tokenEnv = "GITHUB_TOKEN"
	}

	if cleanRepo == "" || cleanHead == "" || cleanTitle == "" || cleanDiffSHA == "" || cleanHeadSHA == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_publish_request", "repo, head, title, diff_sha, and head_sha are required")
		return
	}
	if !isValidEnvVarName(tokenEnv) {
		writeJSONError(w, http.StatusBadRequest, "invalid_token_env", fmt.Sprintf("invalid token_env %q", req.TokenEnv))
		return
	}

	// Refuse protected branches fail-closed BEFORE initializing git/GitHub clients.
	if err := publisher.ValidateNonProtectedHeadBranch(cleanHead); err != nil {
		writePublishError(w, err, "")
		return
	}
	if _, _, err := publisher.ParseTargetRepo(cleanRepo); err != nil {
		writePublishError(w, err, "")
		return
	}
	if err := publisher.ValidateCommitSHA(cleanHeadSHA); err != nil {
		writePublishError(w, err, "")
		return
	}

	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}

	var token string
	if !dryRun {
		token = strings.TrimSpace(s.getenv(tokenEnv))
		if token == "" {
			writeJSONError(w, http.StatusBadRequest, "missing_github_token", fmt.Sprintf("environment variable %s is empty; set a scoped GitHub token or use dry_run=true", tokenEnv))
			return
		}
	}

	pusher, err := s.buildGitPusher(GitPusherRequest{
		RepoDir: cleanRepoDir,
		Remote:  cleanRemote,
		DryRun:  dryRun,
	})
	if err != nil {
		writePublishError(w, err, token)
		return
	}

	ghClient, err := s.buildGitHubClient(GitHubClientRequest{
		BaseURL: publisher.DefaultGitHubBaseURL,
		Token:   token,
		HeadSHA: cleanHeadSHA,
		DryRun:  dryRun,
	})
	if err != nil {
		writePublishError(w, err, token)
		return
	}

	actor := ActorFromContext(r.Context())
	if actor == "" {
		actor = "api-publisher"
	}

	pub, err := publisher.NewPublisher(
		s.store,
		pusher,
		ghClient,
		publisher.WithAllowedRepos(cleanRepo),
		publisher.WithClock(s.clock),
		publisher.WithActor(actor),
	)
	if err != nil {
		writePublishError(w, err, token)
		return
	}

	// Resolve effective attempt_id for response reporting (publisher validates it authoritatively).
	attemptID := req.AttemptID
	if attemptID == "" {
		if task, getErr := s.store.GetTask(projectID, taskID); getErr == nil && len(task.Attempts) > 0 {
			attemptID = task.Attempts[len(task.Attempts)-1].ID
		}
	}

	diffPayload := fmt.Sprintf("approved diff_sha=%s head_sha=%s", cleanDiffSHA, cleanHeadSHA)
	pubRes, err := pub.PublishAuthorizedPR(r.Context(), publisher.PublishRequest{
		ProjectID:   projectID,
		TaskID:      taskID,
		AttemptID:   req.AttemptID,
		TargetRepo:  cleanRepo,
		HeadBranch:  cleanHead,
		BaseBranch:  cleanBase,
		Title:       cleanTitle,
		Body:        req.Body,
		DiffSHA:     cleanDiffSHA,
		HeadSHA:     cleanHeadSHA,
		DiffPayload: diffPayload,
	})
	if err != nil {
		writePublishError(w, err, token)
		return
	}

	resp := PublishTaskResponse{
		ProjectID: projectID,
		TaskID:    taskID,
		AttemptID: attemptID,
		Repo:      cleanRepo,
		Base:      cleanBase,
		Head:      pubRes.PR.HeadBranch,
		Branch:    pubRes.PR.HeadBranch,
		PRNumber:  pubRes.PR.Number,
		PRURL:     pubRes.PR.URL,
		DiffSHA:   cleanDiffSHA,
		HeadSHA:   cleanHeadSHA,
		DryRun:    dryRun,
		CIStatus:  pubRes.CIStatus,
	}

	if req.CollectCI {
		ciEv, ciErr := pub.CollectCIEvidence(r.Context(), publisher.CollectCIRequest{
			ProjectID:  projectID,
			TaskID:     taskID,
			TargetRepo: cleanRepo,
			HeadSHA:    cleanHeadSHA,
		})
		if ciErr != nil {
			writePublishError(w, ciErr, token)
			return
		}
		resp.CIStatus = ciEv.CIStatus
		if len(ciEv.Checks) > 0 {
			resp.CIChecks = ciEv.Checks
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleBenchmarkRun(w http.ResponseWriter, r *http.Request) {
	var req BenchmarkRunRequest
	if !s.decodeOptionalStrictJSON(w, r, &req) {
		return
	}

	tasksDir := strings.TrimSpace(req.TasksDir)
	if tasksDir == "" {
		tasksDir = s.defaultTasksDir
	}
	repoDir := strings.TrimSpace(req.RepoDir)
	if repoDir == "" {
		repoDir = s.defaultRepoDir
	}

	providerName := strings.ToLower(strings.TrimSpace(req.Provider))
	if providerName == "" {
		providerName = "mock"
	}
	if providerName != "mock" && providerName != "openai" {
		writeJSONError(w, http.StatusBadRequest, "invalid_provider", fmt.Sprintf("unsupported provider %q (expected mock or openai)", req.Provider))
		return
	}

	sandboxName := strings.ToLower(strings.TrimSpace(req.Sandbox))
	if sandboxName == "" {
		sandboxName = "mock"
	}
	if sandboxName != "mock" && sandboxName != "lima" {
		writeJSONError(w, http.StatusBadRequest, "invalid_sandbox", fmt.Sprintf("unsupported sandbox %q (expected mock or lima)", req.Sandbox))
		return
	}

	envName := strings.TrimSpace(req.APIKeyEnv)
	if envName == "" {
		envName = "OPENAI_API_KEY"
	}
	if !isValidEnvVarName(envName) {
		writeJSONError(w, http.StatusBadRequest, "invalid_api_key_env", fmt.Sprintf("invalid api_key_env %q", req.APIKeyEnv))
		return
	}

	maxUSD := float64(model.DefaultInitialHardCapUSD)
	if req.MaxUSD != nil {
		maxUSD = *req.MaxUSD
	}
	if !isFinitePositive(maxUSD) || maxUSD > float64(model.Phase0CeilingUSD) {
		writeJSONError(w, http.StatusBadRequest, "invalid_budget", fmt.Sprintf("max_usd must be > 0 and <= %.2f", float64(model.Phase0CeilingUSD)))
		return
	}

	maxCorrections := benchmark.SMA158MaxCorrections
	if req.MaxCorrections != nil {
		maxCorrections = *req.MaxCorrections
	}
	if maxCorrections < 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_max_corrections", "max_corrections must be >= 0")
		return
	}

	assumedWatts := 0.0
	if req.AssumedWatts != nil {
		assumedWatts = *req.AssumedWatts
	}
	if !isFiniteNonNegative(assumedWatts) {
		writeJSONError(w, http.StatusBadRequest, "invalid_assumed_watts", "assumed_watts must be a finite non-negative number")
		return
	}

	var apiKey string
	if providerName == "openai" {
		apiKey = strings.TrimSpace(s.getenv(envName))
		if apiKey == "" {
			writeJSONError(w, http.StatusBadRequest, "missing_api_key", fmt.Sprintf("environment variable %s is empty; set a dedicated pilot API key before calling openai", envName))
			return
		}
	}

	modelID := resolveModelID(providerName, req.Model)

	provider, err := s.buildModelProvider(ModelProviderRequest{
		Purpose:  "benchmark",
		Provider: providerName,
		Model:    modelID,
		APIKey:   apiKey,
		BaseURL:  strings.TrimSpace(req.BaseURL),
	})
	if err != nil {
		writeModelProviderBuildError(w, err, apiKey)
		return
	}

	sbRunner, err := s.buildSandboxRunner(SandboxRunnerRequest{
		Sandbox:        sandboxName,
		LimaHome:       strings.TrimSpace(req.LimaHome),
		LimaInstance:   resolveLimaInstance(req.LimaInstance),
		ManifestPath:   s.manifestPath,
		FactoryCtlPath: s.factoryCtlPath,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "sandbox_config_error", err.Error())
		return
	}

	tmpStateDir, err := os.MkdirTemp("", "fragua-api-bench-*")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "benchmark_state_error", fmt.Sprintf("create temp benchmark state dir: %v", err))
		return
	}
	defer func() {
		_ = os.RemoveAll(tmpStateDir)
	}()

	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)

	guardedProvider := &authFailFastProvider{
		inner:  provider,
		cancel: cancel,
	}

	inPrice, outPrice := defaultInputPriceUSD, defaultOutputPriceUSD
	if providerName == "mock" {
		inPrice, outPrice = 0, 0
	}

	benchCollector := telemetry.NewCollector()
	budgetCap := model.CostUSD(maxUSD)

	runnerCfg := benchmark.RunnerConfig{
		TasksDir: tasksDir,
		RepoDir:  repoDir,
		StateDir: tmpStateDir,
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
		Verifier:       s.benchmarkVerifier,
		Telemetry:      benchCollector,
		MaxCorrections: maxCorrections,
		Clock:          s.clock,
	}
	if assumedWatts > 0 {
		runnerCfg.AssumedHostPowerWatts = assumedWatts
		runnerCfg.EnergyMethod = benchmark.EnergyMethodWallWatts
	}

	runner, err := benchmark.NewRunner(runnerCfg)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "benchmark_config_error", sanitizeSecretMessage(err.Error(), apiKey))
		return
	}

	res, runErr := runner.Run(ctx)
	if runErr != nil {
		if cause := context.Cause(ctx); cause != nil && errors.Is(cause, model.ErrAuthFailed) {
			runErr = cause
		}
		writeModelError(w, runErr, apiKey)
		return
	}

	// Atomically expose the latest benchmark telemetry snapshot to GET /api/v1/telemetry/report.
	s.setTelemetry(benchCollector, res.CompletedAllTasks)

	writeJSON(w, http.StatusOK, BenchmarkRunResponse{
		Result:   res,
		Markdown: benchmark.RenderMarkdown(res),
	})
}

func (s *Server) buildModelProvider(req ModelProviderRequest) (model.Provider, error) {
	if s.modelProviderFactory != nil {
		return s.modelProviderFactory(req)
	}
	switch req.Provider {
	case "mock":
		switch req.Purpose {
		case "smoke":
			return model.NewMockProvider("mock", model.MockStep{
				Response: model.Response{
					ID:       "smoke-mock-1",
					Provider: "mock",
					Model:    req.Model,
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
		case "benchmark":
			return &offlineBenchmarkMockProvider{modelID: req.Model}, nil
		default:
			return model.NewMockProvider("mock",
				model.MockStep{
					Response: model.Response{
						ID:       "run-mock-1",
						Provider: "mock",
						Model:    req.Model,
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
						Model:    req.Model,
						Content:  fmt.Sprintf("Completed bounded offline mock run for task %s.", req.TaskID),
						Usage: model.Usage{
							InputTokens:  64,
							OutputTokens: 24,
						},
						FinishReason: model.FinishStop,
					},
				},
			), nil
		}
	case "openai":
		return openai.NewAdapter(openai.Config{
			BaseURL:    req.BaseURL,
			APIKey:     req.APIKey,
			Model:      req.Model,
			HTTPClient: s.httpClient,
		})
	default:
		return nil, fmt.Errorf("%w: unsupported provider %q", model.ErrInvalidRequest, req.Provider)
	}
}

func (s *Server) buildSandboxRunner(req SandboxRunnerRequest) (sandbox.Runner, error) {
	if s.sandboxRunnerFactory != nil {
		return s.sandboxRunnerFactory(req)
	}
	switch req.Sandbox {
	case "mock":
		return &offlineMockSandboxRunner{}, nil
	case "lima":
		return sandbox.NewLimaRunner(sandbox.LimaRunnerConfig{
			FactoryCtlPath: req.FactoryCtlPath,
			ManifestPath:   req.ManifestPath,
			InstanceName:   req.LimaInstance,
			LimaHome:       req.LimaHome,
		})
	default:
		return nil, fmt.Errorf("unsupported sandbox %q", req.Sandbox)
	}
}

func (s *Server) buildGitPusher(req GitPusherRequest) (publisher.GitPusher, error) {
	if s.gitPusherFactory != nil {
		return s.gitPusherFactory(req)
	}
	if req.DryRun {
		return dryRunGitPusher{}, nil
	}
	return publisher.NewOSGitPusher(publisher.OSGitPusherConfig{
		RepoDir: req.RepoDir,
		Remote:  req.Remote,
	})
}

func (s *Server) buildGitHubClient(req GitHubClientRequest) (publisher.GitHubClient, error) {
	if s.gitHubClientFactory != nil {
		return s.gitHubClientFactory(req)
	}
	if req.DryRun {
		return dryRunGitHubClient{headSHA: req.HeadSHA}, nil
	}
	return publisher.NewHTTPGitHubClient(publisher.GitHubConfig{
		BaseURL:    req.BaseURL,
		Token:      req.Token,
		HTTPClient: s.httpClient,
	})
}

func resolveModelID(providerName, requested string) string {
	if trimmed := strings.TrimSpace(requested); trimmed != "" {
		return trimmed
	}
	if providerName == "openai" {
		return defaultOpenAIModel
	}
	return defaultMockModel
}

func resolveLimaInstance(requested string) string {
	if trimmed := strings.TrimSpace(requested); trimmed != "" {
		return trimmed
	}
	return defaultLimaInstance
}

func buildDefaultTaskPrompt(task state.Task) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Execute approved task %s: %s", task.ID, task.Title)
	if desc := strings.TrimSpace(task.Description); desc != "" {
		fmt.Fprintf(&b, "\n\nDescription: %s", desc)
	}
	if plan, ok := task.CurrentPlan(); ok && strings.TrimSpace(plan.Summary) != "" {
		fmt.Fprintf(&b, "\n\nApproved Plan (v%d): %s", plan.Version, strings.TrimSpace(plan.Summary))
	}
	return b.String()
}

func prepareApprovedTaskForRun(store *state.FileStore, pid state.ProjectID, tid state.TaskID, actor string) error {
	task, err := store.GetTask(pid, tid)
	if err != nil {
		return err
	}
	if !task.HasValidPlanApproval() {
		return nil
	}
	if task.ExecutionStatus == state.ExecutionQueued {
		if _, err := store.TransitionExecution(pid, tid, state.ExecutionPlanning, "plan recorded for approved run", actor); err != nil {
			return err
		}
		task.ExecutionStatus = state.ExecutionPlanning
	}
	if task.ExecutionStatus == state.ExecutionPlanning {
		if _, err := store.TransitionExecution(pid, tid, state.ExecutionAwaitingPlanApproval, "human plan approval verified before run", actor); err != nil {
			return err
		}
	}
	return nil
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

func verifyModelSecretGuardActive() bool {
	synthetic := "synthetic-preflight-" + "ghp_" + "0123456789abcdefghij0123456789"
	_, err := model.ScanRequestForSecrets(model.Request{
		Messages: []model.Message{{Role: model.RoleUser, Content: synthetic}},
	})
	return errors.Is(err, model.ErrSecretDetected)
}

func countDiffLines(unifiedDiff string, binary bool) (additions, deletions int) {
	if binary || unifiedDiff == "" {
		return 0, 0
	}
	inHunk := false
	for _, line := range strings.Split(unifiedDiff, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			inHunk = true
			continue
		}
		if !inHunk {
			continue
		}
		if strings.HasPrefix(line, "+") {
			additions++
		} else if strings.HasPrefix(line, "-") {
			deletions++
		}
	}
	return additions, deletions
}

func capPatchPreview(patch string, maxBytes int) string {
	if maxBytes <= 0 || len(patch) <= maxBytes {
		return patch
	}
	const notice = "\n... [patch preview truncated; full diff_sha preserved]\n"
	limit := maxBytes - len(notice)
	if limit <= 0 {
		return notice
	}
	end := limit
	for end > 0 && !utf8.RuneStart(patch[end]) {
		end--
	}
	return patch[:end] + notice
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

func sanitizeSecretMessage(msg, secret string) string {
	if secret != "" {
		msg = strings.ReplaceAll(msg, secret, "[REDACTED]")
	}
	return msg
}

func writeModelProviderBuildError(w http.ResponseWriter, err error, secret string) {
	msg := sanitizeSecretMessage(err.Error(), secret)
	if errors.Is(err, model.ErrInvalidRequest) {
		writeJSONError(w, http.StatusBadRequest, "provider_config_error", msg)
		return
	}
	writeJSONError(w, http.StatusInternalServerError, "provider_init_error", msg)
}

func writeModelError(w http.ResponseWriter, err error, secret string) {
	msg := sanitizeSecretMessage(err.Error(), secret)
	switch {
	case errors.Is(err, model.ErrSecretDetected):
		writeJSONError(w, http.StatusUnprocessableEntity, "secret_detected", msg)
	case errors.Is(err, model.ErrBudgetExceeded):
		writeJSONError(w, http.StatusPaymentRequired, "budget_exceeded", msg)
	case errors.Is(err, model.ErrAuthFailed):
		writeJSONError(w, http.StatusBadGateway, "provider_auth_failed", msg)
	case errors.Is(err, model.ErrRateLimited):
		writeJSONError(w, http.StatusTooManyRequests, "provider_rate_limited", msg)
	case errors.Is(err, model.ErrTimeout):
		writeJSONError(w, http.StatusGatewayTimeout, "provider_timeout", msg)
	case errors.Is(err, model.ErrProviderUnavailable):
		writeJSONError(w, http.StatusBadGateway, "provider_unavailable", msg)
	case errors.Is(err, model.ErrInvalidRequest), errors.Is(err, model.ErrInvalidToolCall):
		writeJSONError(w, http.StatusBadRequest, "invalid_model_request", msg)
	default:
		writeJSONError(w, http.StatusInternalServerError, "model_error", msg)
	}
}

func writeWorkerRunError(w http.ResponseWriter, err error, secret string) {
	msg := sanitizeSecretMessage(err.Error(), secret)
	switch {
	case errors.Is(err, worker.ErrPlanNotApproved), errors.Is(err, state.ErrApprovalRequired):
		writeJSONError(w, http.StatusConflict, "plan_approval_required", msg)
	case errors.Is(err, control.ErrTaskStopped):
		writeJSONError(w, http.StatusConflict, "task_stopped", msg)
	case errors.Is(err, worker.ErrWorkerBusy), errors.Is(err, state.ErrLeaseConflict):
		writeJSONError(w, http.StatusConflict, "worker_busy", msg)
	case errors.Is(err, state.ErrTaskNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", msg)
	case errors.Is(err, model.ErrSecretDetected),
		errors.Is(err, sandbox.ErrTransferRejected),
		errors.Is(err, worker.ErrBudgetStepsExceeded),
		errors.Is(err, worker.ErrBudgetTokensExceeded),
		errors.Is(err, worker.ErrBudgetTimeExceeded),
		errors.Is(err, worker.ErrToolDisallowed):
		writeJSONError(w, http.StatusUnprocessableEntity, "worker_guard_rejected", msg)
	case errors.Is(err, model.ErrBudgetExceeded),
		errors.Is(err, model.ErrAuthFailed),
		errors.Is(err, model.ErrRateLimited),
		errors.Is(err, model.ErrTimeout),
		errors.Is(err, model.ErrProviderUnavailable),
		errors.Is(err, model.ErrInvalidRequest):
		writeModelError(w, err, secret)
	default:
		writeJSONError(w, http.StatusInternalServerError, "worker_run_error", msg)
	}
}

func writePublishError(w http.ResponseWriter, err error, secret string) {
	msg := sanitizeSecretMessage(err.Error(), secret)
	switch {
	case errors.Is(err, publisher.ErrProtectedBranchForbidden):
		writeJSONError(w, http.StatusForbidden, "protected_branch_forbidden", msg)
	case errors.Is(err, publisher.ErrUnauthorizedRepo):
		writeJSONError(w, http.StatusForbidden, "unauthorized_repo", msg)
	case errors.Is(err, publisher.ErrPublishNotApproved):
		writeJSONError(w, http.StatusConflict, "publish_not_approved", msg)
	case errors.Is(err, publisher.ErrPublishReconciliationRequired), errors.Is(err, state.ErrUnresolvedUncertainOp):
		writeJSONError(w, http.StatusConflict, "publish_reconciliation_required", msg)
	case errors.Is(err, publisher.ErrSecretInDiff):
		writeJSONError(w, http.StatusUnprocessableEntity, "secret_in_diff", msg)
	case errors.Is(err, state.ErrTaskNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", msg)
	case errors.Is(err, publisher.ErrInvalidRequest), errors.Is(err, publisher.ErrCheckSHAMismatch):
		writeJSONError(w, http.StatusBadRequest, "invalid_publish_request", msg)
	case errors.Is(err, publisher.ErrGitHubRateLimited):
		writeJSONError(w, http.StatusTooManyRequests, "github_rate_limited", msg)
	case errors.Is(err, publisher.ErrGitHubAuth), errors.Is(err, publisher.ErrGitHubUnavailable), errors.Is(err, publisher.ErrGitPushFailed):
		writeJSONError(w, http.StatusBadGateway, "publish_upstream_error", msg)
	default:
		writeJSONError(w, http.StatusInternalServerError, "publish_error", msg)
	}
}

// offlineMockSandboxRunner is a thread-safe deterministic sandbox.Runner for offline API runs.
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

// authFailFastProvider cancels the benchmark context immediately on HTTP 401/403
// so invalid credentials fail closed on the first attempt.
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
// benchmark catalog offline without mutating workspaces and cleanly escalating A01/K01.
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
