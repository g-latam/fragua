package sandbox

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// ErrCredentialLeak is returned whenever a forbidden environment variable name,
// malformed env entry, or secret-looking value attempts to cross the sandbox boundary.
var ErrCredentialLeak = errors.New("sandbox credential boundary violation")

// allowedTaskEnvKeys defines the strict allowlist of non-secret runtime variables
// permitted to pass from host orchestration into guest task execution.
var allowedTaskEnvKeys = map[string]bool{
	"CI":             true,
	"FORCE_COLOR":    true,
	"FRAGUA_TASK_ID": true,
	"FRAGUA_WORKDIR": true,
	"GOCACHE":        true,
	"GOFLAGS":        true,
	"GOMODCACHE":     true,
	"GOPATH":         true,
	"HOME":           true,
	"LANG":           true,
	"LC_ALL":         true,
	"NODE_ENV":       true,
	"NO_COLOR":       true,
	"PATH":           true,
	"TERM":           true,
	"TMPDIR":         true,
	"TZ":             true,
}

var forbiddenEnvPrefixes = []string{
	"ANTHROPIC_",
	"AWS_",
	"AZURE_",
	"DOCKER_",
	"GCP_",
	"GEMINI_",
	"GH_",
	"GITHUB_",
	"GIT_CREDENTIAL",
	"GOOGLE_",
	"KUBE",
	"LINEAR_",
	"NETRC",
	"NPM_",
	"OPENAI_",
	"SSH_",
}

var forbiddenEnvSubstrings = []string{
	"API_KEY",
	"APIKEY",
	"AUTH",
	"BEARER",
	"COOKIE",
	"CREDENTIAL",
	"PASSWD",
	"PASSWORD",
	"PRIVATE_KEY",
	"SECRET",
	"SESSION_ID",
	"TOKEN",
}

type secretValuePattern struct {
	name string
	re   *regexp.Regexp
}

var secretValuePatterns = []secretValuePattern{
	{name: "openai_key", re: regexp.MustCompile(`\bsk-(?:proj-|live-|test-)?[A-Za-z0-9_-]{16,}\b`)},
	{name: "anthropic_key", re: regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{12,}\b`)},
	{name: "google_api_key", re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}\b`)},
	{name: "github_token", re: regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`)},
	{name: "github_pat", re: regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`)},
	{name: "aws_access_key", re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{name: "linear_api_key", re: regexp.MustCompile(`\blin_api_[A-Za-z0-9]{12,}\b`)},
	{name: "slack_token", re: regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`)},
	{name: "pem_private_key", re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)},
	{name: "jwt_or_bearer", re: regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[A-Za-z0-9._~+/=-]{16,}`)},
	{name: "jwt_token", re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)},
	{name: "url_credentials", re: regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^/\s:@]+:[^/\s@]+@`)},
}

// SanitizeTaskEnv filters a host-supplied environment map down to the strict
// allowlist of safe guest variables and validates that no allowlisted value
// contains secret material or control-character injection.
// Returned KEY=VALUE entries are sorted deterministically by key.
func SanitizeTaskEnv(input map[string]string) ([]string, error) {
	if len(input) == 0 {
		return nil, nil
	}

	keys := make([]string, 0, len(input))
	for k := range input {
		if allowedTaskEnvKeys[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	sanitized := make([]string, 0, len(keys))
	for _, k := range keys {
		entry := k + "=" + input[k]
		if err := validateEnvEntry(entry); err != nil {
			return nil, err
		}
		sanitized = append(sanitized, entry)
	}

	return sanitized, nil
}

// ValidateNoCredentials inspects a slice of KEY=VALUE environment entries and
// fails closed if any entry is malformed, uses a sensitive/host-credential name,
// contains control-character injection, or carries a secret-looking value.
func ValidateNoCredentials(env []string) error {
	var errs []error
	for _, entry := range env {
		if err := validateEnvEntry(entry); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func validateEnvEntry(entry string) error {
	if strings.ContainsAny(entry, "\x00\r\n") {
		return fmt.Errorf("%w: environment entry contains forbidden control character", ErrCredentialLeak)
	}

	key, val, ok := strings.Cut(entry, "=")
	if !ok || strings.TrimSpace(key) == "" {
		return fmt.Errorf("%w: malformed environment entry", ErrCredentialLeak)
	}

	if reason, forbidden := isForbiddenEnvKey(key); forbidden {
		return fmt.Errorf("%w: forbidden environment variable %q (%s)", ErrCredentialLeak, key, reason)
	}

	if patternName, matched := matchSecretValue(val); matched {
		return fmt.Errorf("%w: secret-like value (%s) detected in %q", ErrCredentialLeak, patternName, key)
	}

	return nil
}

func isForbiddenEnvKey(key string) (string, bool) {
	upper := strings.ToUpper(strings.TrimSpace(key))
	for _, prefix := range forbiddenEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return "forbidden prefix " + prefix, true
		}
	}
	for _, sub := range forbiddenEnvSubstrings {
		if strings.Contains(upper, sub) {
			return "sensitive identifier " + sub, true
		}
	}
	return "", false
}

func matchSecretValue(val string) (string, bool) {
	for _, p := range secretValuePatterns {
		if p.re.MatchString(val) {
			return p.name, true
		}
	}
	return "", false
}
