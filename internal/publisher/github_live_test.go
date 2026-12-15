package publisher

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestLiveGitHubGetCommitChecks exercises a strictly read-only GET against the GitHub
// Checks API when explicitly opted in via FRAGUA_LIVE_GITHUB=1. It skips cleanly by default
// so `go test ./...` stays 100% offline.
func TestLiveGitHubGetCommitChecks(t *testing.T) {
	if os.Getenv("FRAGUA_LIVE_GITHUB") != "1" {
		t.Skip("skipping live GitHub read-only check query (set FRAGUA_LIVE_GITHUB=1 to enable)")
	}

	token := strings.TrimSpace(os.Getenv("FRAGUA_GITHUB_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	}
	if token == "" {
		t.Fatal("FRAGUA_GITHUB_TOKEN or GITHUB_TOKEN must be set when FRAGUA_LIVE_GITHUB=1")
	}

	repoSpec := strings.TrimSpace(os.Getenv("FRAGUA_LIVE_REPO"))
	if repoSpec == "" {
		repoSpec = "g-latam/fragua"
	}
	owner, repo, err := ParseTargetRepo(repoSpec)
	if err != nil {
		t.Fatalf("invalid FRAGUA_LIVE_REPO %q: %v", repoSpec, err)
	}

	sha := strings.TrimSpace(os.Getenv("FRAGUA_LIVE_SHA"))
	if sha == "" {
		t.Fatal("FRAGUA_LIVE_SHA is required when FRAGUA_LIVE_GITHUB=1")
	}
	if err := ValidateCommitSHA(sha); err != nil {
		t.Fatalf("invalid FRAGUA_LIVE_SHA: %v", err)
	}

	client, err := NewHTTPGitHubClient(GitHubConfig{
		BaseURL: strings.TrimSpace(os.Getenv("FRAGUA_GITHUB_API_BASE")),
		Token:   token,
	})
	if err != nil {
		t.Fatalf("NewHTTPGitHubClient() error: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	checks, err := client.GetCommitChecks(ctx, owner, repo, sha)
	if err != nil {
		t.Fatalf("GetCommitChecks(%s/%s@%s) error: %v", owner, repo, sha, err)
	}
	if checks.HeadSHA != sha {
		t.Fatalf("checks.HeadSHA = %q, want %q", checks.HeadSHA, sha)
	}

	// Verify exact SHA match on every returned check run and log redacted summary only.
	summary := make([]string, 0, len(checks.CheckRuns))
	for _, run := range checks.CheckRuns {
		if run.HeadSHA != sha {
			t.Fatalf("check run %q head_sha = %q, want %q", run.Name, run.HeadSHA, sha)
		}
		summary = append(summary, run.Name+"="+run.Status+"/"+run.Conclusion)
	}
	t.Logf("live GitHub checks for %s/%s@%s: total_count=%d returned=%d aggregated=%s checks=[%s]",
		owner, repo, sha, checks.TotalCount, len(checks.CheckRuns), AggregateCIStatus(checks.CheckRuns), strings.Join(summary, ", "))
}
