package sandbox

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestSanitizeTaskEnv_AllowsOnlySafeAllowlistedKeys(t *testing.T) {
	input := map[string]string{
		"LANG":                  "C.UTF-8",
		"LC_ALL":                "C.UTF-8",
		"CI":                    "true",
		"NO_COLOR":              "1",
		"NODE_ENV":              "test",
		"FRAGUA_TASK_ID":        "task-001",
		"OPENAI_API_KEY":        "sk-proj-1234567890abcdef1234567890",
		"ANTHROPIC_API_KEY":     "sk-ant-api03-abcdef1234567890",
		"GEMINI_API_KEY":        "AIzaSyDummyKeyValue1234567890abcdef",
		"GH_TOKEN":              "ghp_1234567890abcdef1234567890abcdef1234",
		"GITHUB_TOKEN":          "github_pat_11ABCDEF0123456789_abcdef0123456789",
		"AWS_SECRET_ACCESS_KEY": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		"SSH_AUTH_SOCK":         "/tmp/ssh-agent.sock",
		"KUBECONFIG":            "/Users/dev/.kube/config",
		"DOCKER_HOST":           "unix:///var/run/docker.sock",
		"CUSTOM_UNKNOWN_VAR":    "should-be-dropped",
	}

	got, err := SanitizeTaskEnv(input)
	if err != nil {
		t.Fatalf("unexpected error sanitizing env: %v", err)
	}

	want := []string{
		"CI=true",
		"FRAGUA_TASK_ID=task-001",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"NODE_ENV=test",
		"NO_COLOR=1",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("SanitizeTaskEnv mismatch:\n got: %v\nwant: %v", got, want)
	}

	if err := ValidateNoCredentials(got); err != nil {
		t.Fatalf("sanitized env failed ValidateNoCredentials: %v", err)
	}
}

func TestSanitizeTaskEnv_RejectsSecretSmuggledInAllowlistedVar(t *testing.T) {
	cases := []struct {
		name string
		key  string
		val  string
	}{
		{"openai key in NODE_ENV", "NODE_ENV", "sk-proj-1234567890abcdef1234567890"},
		{"anthropic key in FRAGUA_TASK_ID", "FRAGUA_TASK_ID", "sk-ant-api03-abcdef1234567890"},
		{"gemini key in LANG", "LANG", "AIzaSyD1234567890abcdefghijk123456789"},
		{"github classic token in CI", "CI", "ghp_1234567890abcdef1234567890abcdef1234"},
		{"github fine-grained pat in CI", "CI", "github_pat_11ABCDEF0123456789_abcdef"},
		{"aws access key in TERM", "TERM", "AKIAIOSFODNN7EXAMPLE"},
		{"pem private key in TZ", "TZ", "-----BEGIN OPENSSH PRIVATE KEY-----"},
		{"bearer token in NO_COLOR", "NO_COLOR", "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature12345"},
		{"newline injection in CI", "CI", "true\nOPENAI_API_KEY=sk-12345678901234567890"},
		{"nul byte in LANG", "LANG", "C.UTF-8\x00extra"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := SanitizeTaskEnv(map[string]string{tc.key: tc.val})
			if err == nil {
				t.Fatalf("expected error for smuggled secret in %s, got nil", tc.key)
			}
			if !errors.Is(err, ErrCredentialLeak) {
				t.Fatalf("expected ErrCredentialLeak, got: %v", err)
			}
		})
	}
}

func TestValidateNoCredentials_RejectsForbiddenNamesAndValues(t *testing.T) {
	cases := []struct {
		name  string
		entry string
	}{
		{"OPENAI_API_KEY", "OPENAI_API_KEY=anything"},
		{"ANTHROPIC_API_KEY", "ANTHROPIC_API_KEY=anything"},
		{"GEMINI_API_KEY", "GEMINI_API_KEY=anything"},
		{"GH_TOKEN", "GH_TOKEN=anything"},
		{"GITHUB_TOKEN", "GITHUB_TOKEN=anything"},
		{"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY_ID=foo"},
		{"AWS_SESSION_TOKEN", "AWS_SESSION_TOKEN=foo"},
		{"SSH_AUTH_SOCK", "SSH_AUTH_SOCK=/tmp/agent"},
		{"KUBECONFIG", "KUBECONFIG=/tmp/kube"},
		{"DOCKER_HOST", "DOCKER_HOST=unix:///var/run/docker.sock"},
		{"LINEAR_API_KEY", "LINEAR_API_KEY=foo"},
		{"MY_CUSTOM_SECRET", "MY_CUSTOM_SECRET=foo"},
		{"DB_PASSWORD", "DB_PASSWORD=hunter2"},
		{"GENERIC_TOKEN", "SERVICE_TOKEN=abc"},
		{"openai value under benign name", "FOO=sk-1234567890abcdefghij1234567890"},
		{"linear key value under benign name", "FOO=lin_api_1234567890abcdefghij"},
		{"url embedded credentials", "FOO=https://user:supersecret@github.com/org/repo.git"},
		{"malformed entry without equals", "JUST_A_KEY"},
		{"empty key", "=value"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateNoCredentials([]string{tc.entry})
			if err == nil {
				t.Fatalf("expected ValidateNoCredentials to reject %q, got nil", tc.entry)
			}
			if !errors.Is(err, ErrCredentialLeak) {
				t.Fatalf("expected ErrCredentialLeak, got: %v", err)
			}
			// Error message must NOT echo raw secret values.
			if strings.Contains(tc.entry, "sk-") && strings.Contains(err.Error(), "sk-1234567890") {
				t.Fatalf("error leaked raw secret value: %v", err)
			}
		})
	}
}

func TestValidateNoCredentials_AcceptsCleanEnv(t *testing.T) {
	clean := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=/work",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"NODE_ENV=test",
		"CI=true",
		"NO_COLOR=1",
	}
	if err := ValidateNoCredentials(clean); err != nil {
		t.Fatalf("expected clean env to pass, got: %v", err)
	}
}
