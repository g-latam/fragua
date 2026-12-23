package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestSettingsEndpoints_GetAndUpdateAndSecurity(t *testing.T) {
	envMap := map[string]string{
		"OPENAI_API_KEY": "",
		"LINEAR_API_KEY": "lin_api_secret_must_never_leak_99999",
		"GITHUB_TOKEN":   "ghp_secret_must_never_leak_1234567890",
	}

	srv, _, _ := newWorkbenchTestServer(t, func(cfg *ServerConfig) {
		cfg.Getenv = func(key string) string { return envMap[key] }
		cfg.HostProbes = HostProbes{
			CheckGitHubCLI: func(_ context.Context) GitHubCLIStatus {
				return GitHubCLIStatus{
					Installed:     true,
					Authenticated: true,
					Account:       "seto-dev",
					Scopes:        []string{"gist", "read:org", "repo"},
				}
			},
			CheckGitRemote: func(_ context.Context, _ string) string {
				return "https://user:ghp_embedded_secret@github.com/g-latam/fragua.git"
			},
			CheckPilotEnvFn: func() (string, bool) {
				return "/Users/test/.config/fragua/pilot.env", false
			},
		}
	})
	h := srv.Handler()

	// 1. GET /api/v1/settings returns framework, 5 stages, issue sources, GitHub PR status, and ZERO raw secrets.
	getRec := doAPIRequest(h, http.MethodGet, "/api/v1/settings", nil, nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/settings status = %d, want 200; body=%s", getRec.Code, getRec.Body.String())
	}
	rawBody := getRec.Body.String()
	for _, secret := range []string{"lin_api_secret", "ghp_secret_must", "ghp_embedded_secret"} {
		if strings.Contains(rawBody, secret) {
			t.Fatalf("GET /api/v1/settings leaked raw secret substring %q", secret)
		}
	}

	var resp SettingsResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal settings: %v", err)
	}
	if resp.Orchestration.Guardrails.Concurrency != 1 || !resp.Orchestration.Guardrails.NoAutoMerge {
		t.Fatalf("guardrails = %+v, want concurrency=1 and no_auto_merge=true", resp.Orchestration.Guardrails)
	}
	if len(resp.Orchestration.Pipeline) != 7 {
		t.Fatalf("pipeline len = %d, want 7", len(resp.Orchestration.Pipeline))
	}
	if len(resp.Stages) != 5 {
		t.Fatalf("stages len = %d, want 5", len(resp.Stages))
	}
	if !resp.Integrations.IssueSources.Linear.Connected || !resp.Integrations.IssueSources.Linear.APIKeyConfigured {
		t.Fatalf("linear = %+v, want connected=true api_key_configured=true", resp.Integrations.IssueSources.Linear)
	}
	if !resp.Integrations.IssueSources.GitHubIssues.Connected || resp.Integrations.IssueSources.GitHubIssues.GHAccount != "seto-dev" {
		t.Fatalf("github_issues = %+v, want connected with gh_account=seto-dev", resp.Integrations.IssueSources.GitHubIssues)
	}
	if resp.Integrations.GitHubPR.RemoteURL != "https://github.com/g-latam/fragua.git" {
		t.Fatalf("remote_url = %q, want credentials stripped", resp.Integrations.GitHubPR.RemoteURL)
	}
	if !resp.Integrations.GitHubPR.MissingWorkflowScope || resp.Integrations.GitHubPR.AutoMergeAllowed {
		t.Fatalf("github_pr = %+v, want missing_workflow_scope=true auto_merge_allowed=false", resp.Integrations.GitHubPR)
	}

	// 2. PUT /api/v1/settings persists stage model changes and integration config durably.
	capUSD := 8.50
	enabled := true
	dryRun := true
	updateBody, _ := json.Marshal(map[string]any{
		"active_source": "linear",
		"stages": []map[string]any{
			{
				"id":          "implementation",
				"provider":    "openai",
				"model":       "gpt-5-mini",
				"api_key_env": "OPENAI_API_KEY",
				"sandbox":     "lima",
				"max_usd":     capUSD,
			},
		},
		"linear": map[string]any{
			"enabled":     enabled,
			"workspace":   "g-latam",
			"team":        "Smartie",
			"project":     "P-SMA-7",
			"api_key_env": "LINEAR_API_KEY",
		},
		"github_pr": map[string]any{
			"enabled":         enabled,
			"repo":            "g-latam/fragua",
			"default_base":    "main",
			"dry_run_default": dryRun,
		},
	})
	putRec := doAPIRequest(h, http.MethodPut, "/api/v1/settings", updateBody, nil)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/settings status = %d, want 200; body=%s", putRec.Code, putRec.Body.String())
	}

	var updated SettingsResponse
	if err := json.Unmarshal(putRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated settings: %v", err)
	}
	if !updated.Persisted || updated.Integrations.IssueSources.ActiveSource != "linear" {
		t.Fatalf("updated = %+v, want persisted=true active_source=linear", updated)
	}
	foundImpl := false
	for _, st := range updated.Stages {
		if st.ID == "implementation" {
			foundImpl = true
			if st.Provider != "openai" || st.Model != "gpt-5-mini" || st.Sandbox != "lima" || st.MaxUSD != 8.50 {
				t.Fatalf("implementation stage = %+v, want openai/gpt-5-mini/lima/8.50", st)
			}
		}
	}
	if !foundImpl {
		t.Fatalf("missing implementation stage in response")
	}

	// 3. Reloading via GET reads persisted settings.json cleanly.
	getRec2 := doAPIRequest(h, http.MethodGet, "/api/v1/settings", nil, nil)
	if getRec2.Code != http.StatusOK {
		t.Fatalf("second GET status = %d, want 200", getRec2.Code)
	}
	var reloaded SettingsResponse
	if err := json.Unmarshal(getRec2.Body.Bytes(), &reloaded); err != nil {
		t.Fatalf("unmarshal reloaded: %v", err)
	}
	if !reloaded.Persisted || reloaded.Integrations.IssueSources.ActiveSource != "linear" {
		t.Fatalf("reloaded = %+v, want persisted active_source=linear", reloaded)
	}

	// 4. Rejects raw keys in env var fields, unknown stages, excessive USD caps, and invalid repos.
	badPayloads := []string{
		`{"stages":[{"id":"unknown_stage","provider":"mock","model":"m","api_key_env":"OPENAI_API_KEY"}]}`,
		`{"stages":[{"id":"smoke","provider":"openai","model":"gpt-5-mini","api_key_env":"sk-raw-secret-123456"}]}`,
		`{"stages":[{"id":"smoke","provider":"openai","model":"gpt-5-mini","api_key_env":"OPENAI_API_KEY","max_usd":2.5}]}`,
		`{"linear":{"api_key_env":"lin_api_raw123"}}`,
		`{"github_pr":{"repo":"not-a-valid-repo"}}`,
		`{"active_source":"jira"}`,
	}
	for i, raw := range badPayloads {
		rec := doAPIRequest(h, http.MethodPut, "/api/v1/settings", []byte(raw), nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("badPayload[%d] status = %d, want 400; body=%s", i, rec.Code, rec.Body.String())
		}
	}

	// 5. Auth parser test for gh auth status output.
	parsed := parseGHAuthStatus("github.com\n  ✓ Logged in to github.com account seto-gh (keyring)\n  - Token scopes: 'gist', 'read:org', 'repo'\n", nil)
	if !parsed.Authenticated || parsed.Account != "seto-gh" || len(parsed.Scopes) != 3 {
		t.Fatalf("parseGHAuthStatus = %+v, want account=seto-gh scopes=3", parsed)
	}
}
