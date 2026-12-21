package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/publisher"
)

const (
	settingsFilename        = "settings.json"
	defaultLinearEnvVar     = "LINEAR_API_KEY"
	defaultGitHubTokenEnv   = "GITHUB_TOKEN"
	defaultOpenAIKeyEnv     = "OPENAI_API_KEY"
	defaultLinearWorkspace  = "g-latam"
	defaultLinearTeam       = "Smartie"
	defaultLinearProject    = "P-SMA-7"
	defaultGitHubRepo       = "g-latam/fragua"
	defaultGitHubBaseBranch = "main"
	defaultGitRemote        = "origin"
)

var validSettingsEnvVarPattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)

// GitHubCLIStatus holds sanitized read-only authentication metadata from local gh CLI.
type GitHubCLIStatus struct {
	Installed     bool     `json:"installed"`
	Authenticated bool     `json:"authenticated"`
	Account       string   `json:"account,omitempty"`
	Scopes        []string `json:"scopes,omitempty"`
	Details       string   `json:"details,omitempty"`
}

// HostProbes allows deterministic testing of local host integration checks without network calls.
type HostProbes struct {
	CheckGitHubCLI  func(ctx context.Context) GitHubCLIStatus
	CheckGitRemote  func(ctx context.Context, remote string) string
	CheckPilotEnvFn func() (string, bool)
}

// OrchestrationPipelineStage describes one step of Fragua's self-hosted agentic execution loop.
type OrchestrationPipelineStage struct {
	Order      int    `json:"order"`
	ID         string `json:"id"`
	Label      string `json:"label"`
	Boundary   string `json:"boundary"`
	StatusNote string `json:"status_note"`
}

// OrchestrationGuardrails summarizes non-negotiable Phase 0 safety invariants.
type OrchestrationGuardrails struct {
	NoAutoMerge           bool    `json:"no_auto_merge"`
	NoAutoDeploy          bool    `json:"no_auto_deploy"`
	HumanOnlyApprovals    bool    `json:"human_only_approvals"`
	SecretGuardEnabled    bool    `json:"secret_guard_enabled"`
	LoopbackOnlyAPI       bool    `json:"loopback_only_api"`
	Concurrency           int     `json:"concurrency"`
	Stage1CapUSD          float64 `json:"stage1_cap_usd"`
	ReviewThresholdUSD    float64 `json:"review_threshold_usd"`
	Phase0CeilingUSD      float64 `json:"phase0_ceiling_usd"`
}

// OrchestrationSettingsInfo describes the active self-hosted orchestration framework.
type OrchestrationSettingsInfo struct {
	Framework       string                       `json:"framework"`
	ExecutionMode   string                       `json:"execution_mode"`
	IsolationDriver string                       `json:"isolation_driver"`
	ManifestPath    string                       `json:"manifest_path"`
	StateDir        string                       `json:"state_dir"`
	PilotEnvPath    string                       `json:"pilot_env_path"`
	PilotEnvPresent bool                         `json:"pilot_env_present"`
	Guardrails      OrchestrationGuardrails      `json:"guardrails"`
	Pipeline        []OrchestrationPipelineStage `json:"pipeline"`
}

// ModelStageConfig represents editable per-stage model routing (env var names only, never raw keys).
type ModelStageConfig struct {
	ID               string  `json:"id"`
	Label            string  `json:"label"`
	Role             string  `json:"role"`
	Provider         string  `json:"provider"`
	Model            string  `json:"model"`
	APIKeyEnv        string  `json:"api_key_env"`
	APIKeyConfigured bool    `json:"api_key_configured"`
	Sandbox          string  `json:"sandbox"`
	MaxUSD           float64 `json:"max_usd"`
}

// LinearIntegrationStatus reports Linear issue-source config & token-free connection state.
type LinearIntegrationStatus struct {
	Enabled          bool   `json:"enabled"`
	Connected        bool   `json:"connected"`
	Status           string `json:"status"`
	Workspace        string `json:"workspace"`
	Team             string `json:"team"`
	Project          string `json:"project"`
	APIKeyEnv        string `json:"api_key_env"`
	APIKeyConfigured bool   `json:"api_key_configured"`
	ScopeNote        string `json:"scope_note"`
}

// GitHubIssuesIntegrationStatus reports GitHub Issues source config & token-free connection state.
type GitHubIssuesIntegrationStatus struct {
	Enabled             bool     `json:"enabled"`
	Connected           bool     `json:"connected"`
	Status              string   `json:"status"`
	Repo                string   `json:"repo"`
	TokenEnv            string   `json:"token_env"`
	TokenConfigured     bool     `json:"token_configured"`
	GHCLIInstalled      bool     `json:"gh_cli_installed"`
	GHCLIAuthenticated  bool     `json:"gh_cli_authenticated"`
	GHAccount           string   `json:"gh_account,omitempty"`
	GHScopes            []string `json:"gh_scopes,omitempty"`
	ConnectionMechanism string   `json:"connection_mechanism"`
}

// IssueSourcesSettings groups all configured work-item / issue trackers.
type IssueSourcesSettings struct {
	ActiveSource string                        `json:"active_source"` // "linear" | "github_issues" | "both" | "manual"
	Linear       LinearIntegrationStatus       `json:"linear"`
	GitHubIssues GitHubIssuesIntegrationStatus `json:"github_issues"`
}

// GitHubPRConnectionStatus reports PR publishing connection state & branch protection invariants.
type GitHubPRConnectionStatus struct {
	Enabled                      bool     `json:"enabled"`
	Connected                    bool     `json:"connected"`
	Status                       string   `json:"status"`
	Repo                         string   `json:"repo"`
	Remote                       string   `json:"remote"`
	RemoteURL                    string   `json:"remote_url,omitempty"`
	DefaultBase                  string   `json:"default_base"`
	TokenEnv                     string   `json:"token_env"`
	TokenConfigured              bool     `json:"token_configured"`
	GHCLIInstalled               bool     `json:"gh_cli_installed"`
	GHCLIAuthenticated           bool     `json:"gh_cli_authenticated"`
	GHAccount                    string   `json:"gh_account,omitempty"`
	GHScopes                     []string `json:"gh_scopes,omitempty"`
	MissingWorkflowScope         bool     `json:"missing_workflow_scope"`
	DryRunDefault                bool     `json:"dry_run_default"`
	AutoMergeAllowed             bool     `json:"auto_merge_allowed"`
	HumanPublishApprovalRequired bool     `json:"human_publish_approval_required"`
	ProtectedBranches            []string `json:"protected_branches"`
}

// IntegrationsSettings groups issue-source and PR-publisher connections.
type IntegrationsSettings struct {
	IssueSources IssueSourcesSettings     `json:"issue_sources"`
	GitHubPR     GitHubPRConnectionStatus `json:"github_pr"`
}

// SettingsResponse is returned by GET /api/v1/settings and PUT /api/v1/settings.
type SettingsResponse struct {
	Orchestration OrchestrationSettingsInfo `json:"orchestration"`
	Stages        []ModelStageConfig        `json:"stages"`
	Integrations  IntegrationsSettings      `json:"integrations"`
	Persisted     bool                      `json:"persisted"`
	UpdatedAt     string                    `json:"updated_at,omitempty"`
}

// UpdateStageInput updates one stage's model routing (strict JSON, env var names only).
type UpdateStageInput struct {
	ID        string   `json:"id"`
	Provider  string   `json:"provider"`
	Model     string   `json:"model"`
	APIKeyEnv string   `json:"api_key_env"`
	Sandbox   string   `json:"sandbox,omitempty"`
	MaxUSD    *float64 `json:"max_usd,omitempty"`
}

// UpdateLinearInput updates Linear issue-source settings (env var name only).
type UpdateLinearInput struct {
	Enabled   *bool  `json:"enabled,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Team      string `json:"team,omitempty"`
	Project   string `json:"project,omitempty"`
	APIKeyEnv string `json:"api_key_env,omitempty"`
}

// UpdateGitHubIssuesInput updates GitHub Issues source settings (env var name only).
type UpdateGitHubIssuesInput struct {
	Enabled  *bool  `json:"enabled,omitempty"`
	Repo     string `json:"repo,omitempty"`
	TokenEnv string `json:"token_env,omitempty"`
}

// UpdateGitHubPRInput updates GitHub PR connection settings (env var name only).
type UpdateGitHubPRInput struct {
	Enabled       *bool  `json:"enabled,omitempty"`
	Repo          string `json:"repo,omitempty"`
	Remote        string `json:"remote,omitempty"`
	DefaultBase   string `json:"default_base,omitempty"`
	TokenEnv      string `json:"token_env,omitempty"`
	DryRunDefault *bool  `json:"dry_run_default,omitempty"`
}

// UpdateSettingsRequest is the strict JSON payload for PUT /api/v1/settings.
type UpdateSettingsRequest struct {
	Stages       []UpdateStageInput       `json:"stages,omitempty"`
	ActiveSource string                   `json:"active_source,omitempty"`
	Linear       *UpdateLinearInput       `json:"linear,omitempty"`
	GitHubIssues *UpdateGitHubIssuesInput `json:"github_issues,omitempty"`
	GitHubPR     *UpdateGitHubPRInput     `json:"github_pr,omitempty"`
}

// persistedSettings is the token-free JSON document stored under <stateDir>/settings.json.
type persistedSettings struct {
	SchemaVersion int                       `json:"schema_version"`
	UpdatedAt     string                    `json:"updated_at"`
	Stages        []persistedStageConfig    `json:"stages"`
	ActiveSource  string                    `json:"active_source"`
	Linear        persistedLinearConfig     `json:"linear"`
	GitHubIssues  persistedGHIssuesConfig   `json:"github_issues"`
	GitHubPR      persistedGHPRConfig       `json:"github_pr"`
}

type persistedStageConfig struct {
	ID        string  `json:"id"`
	Provider  string  `json:"provider"`
	Model     string  `json:"model"`
	APIKeyEnv string  `json:"api_key_env"`
	Sandbox   string  `json:"sandbox"`
	MaxUSD    float64 `json:"max_usd"`
}

type persistedLinearConfig struct {
	Enabled   bool   `json:"enabled"`
	Workspace string `json:"workspace"`
	Team      string `json:"team"`
	Project   string `json:"project"`
	APIKeyEnv string `json:"api_key_env"`
}

type persistedGHIssuesConfig struct {
	Enabled  bool   `json:"enabled"`
	Repo     string `json:"repo"`
	TokenEnv string `json:"token_env"`
}

type persistedGHPRConfig struct {
	Enabled       bool   `json:"enabled"`
	Repo          string `json:"repo"`
	Remote        string `json:"remote"`
	DefaultBase   string `json:"default_base"`
	TokenEnv      string `json:"token_env"`
	DryRunDefault bool   `json:"dry_run_default"`
}

type stageDefinition struct {
	ID             string
	Label          string
	Role           string
	DefaultSandbox string
	DefaultMaxUSD  float64
	CeilingUSD     float64
}

var canonicalStages = []stageDefinition{
	{
		ID:             "smoke",
		Label:          "Model Smoke & Secret Guard",
		Role:           "Pre-flight structured tool-call verification and leak self-check",
		DefaultSandbox: "local",
		DefaultMaxUSD:  0.05,
		CeilingUSD:     maxSmokeBudgetUSD,
	},
	{
		ID:             "planning",
		Label:          "Plan Authoring & Hashing",
		Role:           "Produces immutable SHA-256 plan revisions awaiting human approval",
		DefaultSandbox: "local",
		DefaultMaxUSD:  1.00,
		CeilingUSD:     maxRunBudgetUSD,
	},
	{
		ID:             "implementation",
		Label:          "Scoped Worker Execution",
		Role:           "Runs bounded read/edit/test tool loop inside ephemeral isolation",
		DefaultSandbox: "mock",
		DefaultMaxUSD:  5.00,
		CeilingUSD:     maxRunBudgetUSD,
	},
	{
		ID:             "review_diff",
		Label:          "Diff Packaging & Verification",
		Role:           "Deterministic SHA-256 diff, secret scan, and lint/test verification",
		DefaultSandbox: "local",
		DefaultMaxUSD:  1.00,
		CeilingUSD:     maxRunBudgetUSD,
	},
	{
		ID:             "benchmark",
		Label:          "10-Task SMA-158 Benchmark",
		Role:           "Sequential (concurrency=1) catalog evaluation against BASELINE.md",
		DefaultSandbox: "mock",
		DefaultMaxUSD:  100.00,
		CeilingUSD:     float64(model.Phase0CeilingUSD),
	},
}

func defaultPersistedSettings() persistedSettings {
	stages := make([]persistedStageConfig, 0, len(canonicalStages))
	for _, def := range canonicalStages {
		stages = append(stages, persistedStageConfig{
			ID:        def.ID,
			Provider:  "mock",
			Model:     defaultMockModel,
			APIKeyEnv: defaultOpenAIKeyEnv,
			Sandbox:   def.DefaultSandbox,
			MaxUSD:    def.DefaultMaxUSD,
		})
	}
	return persistedSettings{
		SchemaVersion: 1,
		ActiveSource:  "both",
		Stages:        stages,
		Linear: persistedLinearConfig{
			Enabled:   true,
			Workspace: defaultLinearWorkspace,
			Team:      defaultLinearTeam,
			Project:   defaultLinearProject,
			APIKeyEnv: defaultLinearEnvVar,
		},
		GitHubIssues: persistedGHIssuesConfig{
			Enabled:  true,
			Repo:     defaultGitHubRepo,
			TokenEnv: defaultGitHubTokenEnv,
		},
		GitHubPR: persistedGHPRConfig{
			Enabled:       true,
			Repo:          defaultGitHubRepo,
			Remote:        defaultGitRemote,
			DefaultBase:   defaultGitHubBaseBranch,
			TokenEnv:      defaultGitHubTokenEnv,
			DryRunDefault: true,
		},
	}
}

func (s *Server) settingsFilePath() string {
	if s.stateDir == "" {
		return ""
	}
	return filepath.Join(s.stateDir, settingsFilename)
}

func (s *Server) loadPersistedSettings() (persistedSettings, bool) {
	cfg := defaultPersistedSettings()
	path := s.settingsFilePath()
	if path == "" {
		return cfg, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, false
	}
	var loaded persistedSettings
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return cfg, false
	}
	return mergeWithDefaults(cfg, loaded), true
}

func mergeWithDefaults(base, loaded persistedSettings) persistedSettings {
	out := base
	if loaded.UpdatedAt != "" {
		out.UpdatedAt = loaded.UpdatedAt
	}
	if loaded.ActiveSource != "" {
		out.ActiveSource = loaded.ActiveSource
	}

	byID := make(map[string]persistedStageConfig, len(loaded.Stages))
	for _, st := range loaded.Stages {
		byID[st.ID] = st
	}
	for i := range out.Stages {
		if saved, ok := byID[out.Stages[i].ID]; ok {
			if saved.Provider == "mock" || saved.Provider == "openai" {
				out.Stages[i].Provider = saved.Provider
			}
			if strings.TrimSpace(saved.Model) != "" {
				out.Stages[i].Model = strings.TrimSpace(saved.Model)
			}
			if validSettingsEnvVarPattern.MatchString(strings.TrimSpace(saved.APIKeyEnv)) {
				out.Stages[i].APIKeyEnv = strings.TrimSpace(saved.APIKeyEnv)
			}
			if saved.Sandbox == "mock" || saved.Sandbox == "lima" || saved.Sandbox == "local" {
				out.Stages[i].Sandbox = saved.Sandbox
			}
			if isFiniteNonNegative(saved.MaxUSD) {
				out.Stages[i].MaxUSD = saved.MaxUSD
			}
		}
	}

	out.Linear.Enabled = loaded.Linear.Enabled
	if strings.TrimSpace(loaded.Linear.Workspace) != "" {
		out.Linear.Workspace = strings.TrimSpace(loaded.Linear.Workspace)
	}
	if strings.TrimSpace(loaded.Linear.Team) != "" {
		out.Linear.Team = strings.TrimSpace(loaded.Linear.Team)
	}
	if strings.TrimSpace(loaded.Linear.Project) != "" {
		out.Linear.Project = strings.TrimSpace(loaded.Linear.Project)
	}
	if validSettingsEnvVarPattern.MatchString(strings.TrimSpace(loaded.Linear.APIKeyEnv)) {
		out.Linear.APIKeyEnv = strings.TrimSpace(loaded.Linear.APIKeyEnv)
	}

	out.GitHubIssues.Enabled = loaded.GitHubIssues.Enabled
	if strings.TrimSpace(loaded.GitHubIssues.Repo) != "" {
		out.GitHubIssues.Repo = strings.TrimSpace(loaded.GitHubIssues.Repo)
	}
	if validSettingsEnvVarPattern.MatchString(strings.TrimSpace(loaded.GitHubIssues.TokenEnv)) {
		out.GitHubIssues.TokenEnv = strings.TrimSpace(loaded.GitHubIssues.TokenEnv)
	}

	out.GitHubPR.Enabled = loaded.GitHubPR.Enabled
	if strings.TrimSpace(loaded.GitHubPR.Repo) != "" {
		out.GitHubPR.Repo = strings.TrimSpace(loaded.GitHubPR.Repo)
	}
	if strings.TrimSpace(loaded.GitHubPR.Remote) != "" {
		out.GitHubPR.Remote = strings.TrimSpace(loaded.GitHubPR.Remote)
	}
	if strings.TrimSpace(loaded.GitHubPR.DefaultBase) != "" {
		out.GitHubPR.DefaultBase = strings.TrimSpace(loaded.GitHubPR.DefaultBase)
	}
	if validSettingsEnvVarPattern.MatchString(strings.TrimSpace(loaded.GitHubPR.TokenEnv)) {
		out.GitHubPR.TokenEnv = strings.TrimSpace(loaded.GitHubPR.TokenEnv)
	}
	out.GitHubPR.DryRunDefault = loaded.GitHubPR.DryRunDefault
	return out
}

func (s *Server) savePersistedSettings(cfg persistedSettings) error {
	path := s.settingsFilePath()
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create settings dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal settings: %w", err)
	}
	data = append(data, '\n')
	tmp := fmt.Sprintf("%s.tmp.%d", path, s.clock().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write temp settings: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename settings: %w", err)
	}
	return nil
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	s.settingsMu.RLock()
	cfg, persisted := s.loadPersistedSettings()
	s.settingsMu.RUnlock()

	resp := s.buildSettingsResponse(r.Context(), cfg, persisted)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req UpdateSettingsRequest
	if !s.decodeStrictJSON(w, r, &req) {
		return
	}

	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()

	cfg, _ := s.loadPersistedSettings()

	if len(req.Stages) > 0 {
		defsByID := make(map[string]stageDefinition, len(canonicalStages))
		for _, def := range canonicalStages {
			defsByID[def.ID] = def
		}
		idxByID := make(map[string]int, len(cfg.Stages))
		for i, st := range cfg.Stages {
			idxByID[st.ID] = i
		}

		for _, upd := range req.Stages {
			id := strings.TrimSpace(upd.ID)
			def, ok := defsByID[id]
			if !ok {
				writeJSONError(w, http.StatusBadRequest, "invalid_stage_id", fmt.Sprintf("unknown orchestration stage %q", upd.ID))
				return
			}
			prov := strings.ToLower(strings.TrimSpace(upd.Provider))
			if prov != "mock" && prov != "openai" {
				writeJSONError(w, http.StatusBadRequest, "invalid_provider", fmt.Sprintf("stage %s provider must be mock or openai", id))
				return
			}
			modelName := strings.TrimSpace(upd.Model)
			if modelName == "" {
				modelName = resolveModelID(prov, "")
			}
			if len(modelName) > 128 {
				writeJSONError(w, http.StatusBadRequest, "invalid_model", fmt.Sprintf("stage %s model exceeds 128 characters", id))
				return
			}
			envName := strings.TrimSpace(upd.APIKeyEnv)
			if envName == "" {
				envName = defaultOpenAIKeyEnv
			}
			if !validSettingsEnvVarPattern.MatchString(envName) {
				writeJSONError(w, http.StatusBadRequest, "invalid_api_key_env", fmt.Sprintf("stage %s api_key_env must be an env var name (e.g. OPENAI_API_KEY), never a raw key", id))
				return
			}
			sb := strings.ToLower(strings.TrimSpace(upd.Sandbox))
			if sb == "" {
				sb = cfg.Stages[idxByID[id]].Sandbox
			}
			if sb != "mock" && sb != "lima" && sb != "local" {
				writeJSONError(w, http.StatusBadRequest, "invalid_sandbox", fmt.Sprintf("stage %s sandbox must be mock, lima, or local", id))
				return
			}
			maxUSD := cfg.Stages[idxByID[id]].MaxUSD
			if upd.MaxUSD != nil {
				maxUSD = *upd.MaxUSD
			}
			if !isFiniteNonNegative(maxUSD) || maxUSD > def.CeilingUSD {
				writeJSONError(w, http.StatusBadRequest, "invalid_budget", fmt.Sprintf("stage %s max_usd must be between 0 and %.2f", id, def.CeilingUSD))
				return
			}

			i := idxByID[id]
			cfg.Stages[i] = persistedStageConfig{
				ID:        id,
				Provider:  prov,
				Model:     modelName,
				APIKeyEnv: envName,
				Sandbox:   sb,
				MaxUSD:    maxUSD,
			}
		}
	}

	if active := strings.ToLower(strings.TrimSpace(req.ActiveSource)); active != "" {
		if active != "linear" && active != "github_issues" && active != "both" && active != "manual" {
			writeJSONError(w, http.StatusBadRequest, "invalid_active_source", "active_source must be linear, github_issues, both, or manual")
			return
		}
		cfg.ActiveSource = active
	}

	if req.Linear != nil {
		if req.Linear.Enabled != nil {
			cfg.Linear.Enabled = *req.Linear.Enabled
		}
		if ws := strings.TrimSpace(req.Linear.Workspace); ws != "" {
			cfg.Linear.Workspace = ws
		}
		if tm := strings.TrimSpace(req.Linear.Team); tm != "" {
			cfg.Linear.Team = tm
		}
		if proj := strings.TrimSpace(req.Linear.Project); proj != "" {
			cfg.Linear.Project = proj
		}
		if env := strings.TrimSpace(req.Linear.APIKeyEnv); env != "" {
			if !validSettingsEnvVarPattern.MatchString(env) {
				writeJSONError(w, http.StatusBadRequest, "invalid_api_key_env", "linear api_key_env must be an env var name (e.g. LINEAR_API_KEY), never a raw key")
				return
			}
			cfg.Linear.APIKeyEnv = env
		}
	}

	if req.GitHubIssues != nil {
		if req.GitHubIssues.Enabled != nil {
			cfg.GitHubIssues.Enabled = *req.GitHubIssues.Enabled
		}
		if repo := strings.TrimSpace(req.GitHubIssues.Repo); repo != "" {
			if _, _, err := publisher.ParseTargetRepo(repo); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid_repo", "github_issues repo must be formatted as owner/repo")
				return
			}
			cfg.GitHubIssues.Repo = repo
		}
		if env := strings.TrimSpace(req.GitHubIssues.TokenEnv); env != "" {
			if !validSettingsEnvVarPattern.MatchString(env) {
				writeJSONError(w, http.StatusBadRequest, "invalid_token_env", "github_issues token_env must be an env var name (e.g. GITHUB_TOKEN), never a raw token")
				return
			}
			cfg.GitHubIssues.TokenEnv = env
		}
	}

	if req.GitHubPR != nil {
		if req.GitHubPR.Enabled != nil {
			cfg.GitHubPR.Enabled = *req.GitHubPR.Enabled
		}
		if repo := strings.TrimSpace(req.GitHubPR.Repo); repo != "" {
			if _, _, err := publisher.ParseTargetRepo(repo); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid_repo", "github_pr repo must be formatted as owner/repo")
				return
			}
			cfg.GitHubPR.Repo = repo
		}
		if remote := strings.TrimSpace(req.GitHubPR.Remote); remote != "" {
			if strings.ContainsAny(remote, " \t\r\n/\\") {
				writeJSONError(w, http.StatusBadRequest, "invalid_remote", "github_pr remote must be a clean git remote name")
				return
			}
			cfg.GitHubPR.Remote = remote
		}
		if base := strings.TrimSpace(req.GitHubPR.DefaultBase); base != "" {
			if strings.ContainsAny(base, " \t\r\n") || strings.Contains(base, "..") {
				writeJSONError(w, http.StatusBadRequest, "invalid_base", "github_pr default_base must be a valid branch name")
				return
			}
			cfg.GitHubPR.DefaultBase = base
		}
		if env := strings.TrimSpace(req.GitHubPR.TokenEnv); env != "" {
			if !validSettingsEnvVarPattern.MatchString(env) {
				writeJSONError(w, http.StatusBadRequest, "invalid_token_env", "github_pr token_env must be an env var name (e.g. GITHUB_TOKEN), never a raw token")
				return
			}
			cfg.GitHubPR.TokenEnv = env
		}
		if req.GitHubPR.DryRunDefault != nil {
			cfg.GitHubPR.DryRunDefault = *req.GitHubPR.DryRunDefault
		}
	}

	cfg.UpdatedAt = s.clock().UTC().Format(time.RFC3339)
	if err := s.savePersistedSettings(cfg); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "settings_save_error", err.Error())
		return
	}

	resp := s.buildSettingsResponse(r.Context(), cfg, s.settingsFilePath() != "")
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) buildSettingsResponse(ctx context.Context, cfg persistedSettings, persisted bool) SettingsResponse {
	ghCLI := s.probeGitHubCLI(ctx)
	remoteURL := s.probeGitRemote(ctx, cfg.GitHubPR.Remote)
	pilotEnvPath, pilotEnvPresent := s.probePilotEnv()

	stages := make([]ModelStageConfig, 0, len(canonicalStages))
	cfgByID := make(map[string]persistedStageConfig, len(cfg.Stages))
	for _, st := range cfg.Stages {
		cfgByID[st.ID] = st
	}
	for _, def := range canonicalStages {
		st := cfgByID[def.ID]
		envName := st.APIKeyEnv
		if envName == "" {
			envName = defaultOpenAIKeyEnv
		}
		stages = append(stages, ModelStageConfig{
			ID:               def.ID,
			Label:            def.Label,
			Role:             def.Role,
			Provider:         st.Provider,
			Model:            st.Model,
			APIKeyEnv:        envName,
			APIKeyConfigured: strings.TrimSpace(s.getenv(envName)) != "",
			Sandbox:          st.Sandbox,
			MaxUSD:           st.MaxUSD,
		})
	}

	linearKeySet := strings.TrimSpace(s.getenv(cfg.Linear.APIKeyEnv)) != ""
	linearStatus := "disabled"
	if cfg.Linear.Enabled {
		if linearKeySet {
			linearStatus = "configured"
		} else {
			linearStatus = "missing_api_key"
		}
	}

	ghIssuesTokenSet := strings.TrimSpace(s.getenv(cfg.GitHubIssues.TokenEnv)) != ""
	ghIssuesConnected := cfg.GitHubIssues.Enabled && (ghIssuesTokenSet || ghCLI.Authenticated)
	ghIssuesStatus := "disabled"
	ghIssuesMech := "none"
	if cfg.GitHubIssues.Enabled {
		switch {
		case ghIssuesTokenSet && ghCLI.Authenticated:
			ghIssuesStatus = "connected"
			ghIssuesMech = fmt.Sprintf("env:%s + gh_cli", cfg.GitHubIssues.TokenEnv)
		case ghIssuesTokenSet:
			ghIssuesStatus = "connected"
			ghIssuesMech = fmt.Sprintf("env:%s", cfg.GitHubIssues.TokenEnv)
		case ghCLI.Authenticated:
			ghIssuesStatus = "connected"
			ghIssuesMech = "gh_cli"
		default:
			ghIssuesStatus = "disconnected"
			ghIssuesMech = "unauthenticated"
		}
	}

	ghPRTokenSet := strings.TrimSpace(s.getenv(cfg.GitHubPR.TokenEnv)) != ""
	ghPRConnected := cfg.GitHubPR.Enabled && (ghPRTokenSet || ghCLI.Authenticated)
	ghPRStatus := "disabled"
	if cfg.GitHubPR.Enabled {
		switch {
		case ghPRTokenSet:
			ghPRStatus = "ready_live_publish"
		case ghCLI.Authenticated:
			ghPRStatus = "gh_cli_authenticated_dry_run_only"
		default:
			ghPRStatus = "dry_run_only"
		}
	}
	hasWorkflowScope := false
	for _, sc := range ghCLI.Scopes {
		if strings.EqualFold(strings.TrimSpace(sc), "workflow") {
			hasWorkflowScope = true
			break
		}
	}

	isolationDriver := "Lima / Apple Virtualization (vz)"
	if s.manifestPath == "" {
		isolationDriver = "mock (no manifest configured)"
	}

	return SettingsResponse{
		Orchestration: OrchestrationSettingsInfo{
			Framework:       "Fragua Self-Hosted Go Orchestrator (Zero-Dependency Stdlib)",
			ExecutionMode:   "local-host-loopback",
			IsolationDriver: isolationDriver,
			ManifestPath:    s.manifestPath,
			StateDir:        s.stateDir,
			PilotEnvPath:    pilotEnvPath,
			PilotEnvPresent: pilotEnvPresent,
			Guardrails: OrchestrationGuardrails{
				NoAutoMerge:        true,
				NoAutoDeploy:       true,
				HumanOnlyApprovals: true,
				SecretGuardEnabled: true,
				LoopbackOnlyAPI:    true,
				Concurrency:        1,
				Stage1CapUSD:       float64(model.DefaultInitialHardCapUSD),
				ReviewThresholdUSD: 250.0,
				Phase0CeilingUSD:   float64(model.Phase0CeilingUSD),
			},
			Pipeline: []OrchestrationPipelineStage{
				{Order: 1, ID: "control_plane", Label: "Local API & Durable Store", Boundary: "127.0.0.1 loopback + Bearer", StatusNote: "FileStore + Append-Only Audit Log"},
				{Order: 2, ID: "plan_gate", Label: "Plan Approval Gate", Boundary: "actor_type=human + SHA-256", StatusNote: "Blocks worker execution until approved"},
				{Order: 3, ID: "worker_loop", Label: "Bounded Worker Loop", Boundary: "max_steps + max_usd + stop latch", StatusNote: "Concurrency=1 single implementer"},
				{Order: 4, ID: "sandbox", Label: "Ephemeral Isolation", Boundary: "Lima/VZ microVM or offline mock", StatusNote: "No host secrets mounted"},
				{Order: 5, ID: "model_guard", Label: "Model Adapter & Secret Guard", Boundary: "Pre-flight leak scan + Cost Ledger", StatusNote: "Fails closed before external API call"},
				{Order: 6, ID: "diff_gate", Label: "Redacted Diff & Publish Gate", Boundary: "Exact diff_sha + head_sha binding", StatusNote: "Stale hash invalidation, zero retries"},
				{Order: 7, ID: "pr_ci", Label: "Authorized PR + Independent CI", Boundary: "Protected branches forbidden", StatusNote: "Never auto-merges; human review required"},
			},
		},
		Stages: stages,
		Integrations: IntegrationsSettings{
			IssueSources: IssueSourcesSettings{
				ActiveSource: cfg.ActiveSource,
				Linear: LinearIntegrationStatus{
					Enabled:          cfg.Linear.Enabled,
					Connected:        cfg.Linear.Enabled && linearKeySet,
					Status:           linearStatus,
					Workspace:        cfg.Linear.Workspace,
					Team:             cfg.Linear.Team,
					Project:          cfg.Linear.Project,
					APIKeyEnv:        cfg.Linear.APIKeyEnv,
					APIKeyConfigured: linearKeySet,
					ScopeNote:        "Phase 0 policy: automatic Linear webhook/polling sync is out of scope; work items are tracked manually or via operator MCP tooling.",
				},
				GitHubIssues: GitHubIssuesIntegrationStatus{
					Enabled:             cfg.GitHubIssues.Enabled,
					Connected:           ghIssuesConnected,
					Status:              ghIssuesStatus,
					Repo:                cfg.GitHubIssues.Repo,
					TokenEnv:            cfg.GitHubIssues.TokenEnv,
					TokenConfigured:     ghIssuesTokenSet,
					GHCLIInstalled:      ghCLI.Installed,
					GHCLIAuthenticated:  ghCLI.Authenticated,
					GHAccount:           ghCLI.Account,
					GHScopes:            ghCLI.Scopes,
					ConnectionMechanism: ghIssuesMech,
				},
			},
			GitHubPR: GitHubPRConnectionStatus{
				Enabled:                      cfg.GitHubPR.Enabled,
				Connected:                    ghPRConnected,
				Status:                       ghPRStatus,
				Repo:                         cfg.GitHubPR.Repo,
				Remote:                       cfg.GitHubPR.Remote,
				RemoteURL:                    remoteURL,
				DefaultBase:                  cfg.GitHubPR.DefaultBase,
				TokenEnv:                     cfg.GitHubPR.TokenEnv,
				TokenConfigured:              ghPRTokenSet,
				GHCLIInstalled:               ghCLI.Installed,
				GHCLIAuthenticated:           ghCLI.Authenticated,
				GHAccount:                    ghCLI.Account,
				GHScopes:                     ghCLI.Scopes,
				MissingWorkflowScope:         ghCLI.Authenticated && !hasWorkflowScope,
				DryRunDefault:                cfg.GitHubPR.DryRunDefault,
				AutoMergeAllowed:             false,
				HumanPublishApprovalRequired: true,
				ProtectedBranches:            []string{"main", "master", "release/*"},
			},
		},
		Persisted: persisted,
		UpdatedAt: cfg.UpdatedAt,
	}
}

func (s *Server) probeGitHubCLI(ctx context.Context) GitHubCLIStatus {
	if s.hostProbes.CheckGitHubCLI != nil {
		return s.hostProbes.CheckGitHubCLI(ctx)
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return GitHubCLIStatus{Installed: false, Authenticated: false, Details: "gh CLI not found in PATH"}
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, "gh", "auth", "status").CombinedOutput()
	return parseGHAuthStatus(string(out), err)
}

func parseGHAuthStatus(raw string, cmdErr error) GitHubCLIStatus {
	status := GitHubCLIStatus{
		Installed:     true,
		Authenticated: cmdErr == nil,
	}
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)
		if idx := strings.Index(lower, "logged in to github.com account "); idx >= 0 {
			rest := trimmed[idx+len("logged in to github.com account "):]
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				status.Account = strings.Trim(fields[0], "()")
				status.Authenticated = true
			}
		} else if idx := strings.Index(lower, "logged in to github.com as "); idx >= 0 {
			rest := trimmed[idx+len("logged in to github.com as "):]
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				status.Account = strings.Trim(fields[0], "()")
				status.Authenticated = true
			}
		}
		if idx := strings.Index(lower, "token scopes:"); idx >= 0 {
			scopePart := trimmed[idx+len("token scopes:"):]
			parts := strings.Split(scopePart, ",")
			scopes := make([]string, 0, len(parts))
			for _, p := range parts {
				clean := strings.Trim(strings.TrimSpace(p), "'\"")
				if clean != "" {
					scopes = append(scopes, clean)
				}
			}
			status.Scopes = scopes
		}
	}
	if !status.Authenticated {
		status.Details = "not authenticated in gh CLI"
	}
	return status
}

func (s *Server) probeGitRemote(ctx context.Context, remote string) string {
	if s.hostProbes.CheckGitRemote != nil {
		return sanitizeGitRemoteURL(s.hostProbes.CheckGitRemote(ctx, remote))
	}
	cleanRemote := strings.TrimSpace(remote)
	if cleanRemote == "" {
		cleanRemote = defaultGitRemote
	}
	repoDir := "."
	if s.manifestPath != "" {
		if abs, err := filepath.Abs(s.manifestPath); err == nil {
			cand := filepath.Dir(filepath.Dir(filepath.Dir(abs)))
			if info, statErr := os.Stat(cand); statErr == nil && info.IsDir() {
				repoDir = cand
			}
		}
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, "git", "-C", repoDir, "remote", "get-url", cleanRemote).Output()
	if err != nil {
		return ""
	}
	return sanitizeGitRemoteURL(strings.TrimSpace(string(out)))
}

func sanitizeGitRemoteURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		if u, err := url.Parse(trimmed); err == nil {
			u.User = nil
			return u.String()
		}
	}
	return trimmed
}

func (s *Server) probePilotEnv() (string, bool) {
	if s.hostProbes.CheckPilotEnvFn != nil {
		return s.hostProbes.CheckPilotEnvFn()
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "~/.config/fragua/pilot.env", false
	}
	p := filepath.Join(home, ".config", "fragua", "pilot.env")
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return p, false
	}
	return p, true
}

var _ = errors.New
