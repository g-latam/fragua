package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns: make(chan net.Conn),
		done:  make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return pipeAddr("github.offline.test")
}

func (l *pipeListener) DialContext(ctx context.Context) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	select {
	case l.conns <- serverConn:
		return clientConn, nil
	case <-l.done:
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, ctx.Err()
	}
}

// newOfflineGitHubServer starts a real httptest.Server over an in-memory net.Pipe
// listener so HTTP/1.1 framing is exercised completely offline with zero sockets.
func newOfflineGitHubServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	ln := newPipeListener()
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener = ln
	srv.Start()
	srv.Client().Transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return ln.DialContext(ctx)
		},
	}
	t.Cleanup(srv.Close)
	return srv
}

func TestNewHTTPGitHubClientValidation(t *testing.T) {
	if _, err := NewHTTPGitHubClient(GitHubConfig{}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("empty config error = %v, want ErrInvalidRequest", err)
	}
	if _, err := NewHTTPGitHubClient(GitHubConfig{Token: "offline-tok", BaseURL: "ftp://bad.local"}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalid baseURL error = %v, want ErrInvalidRequest", err)
	}
	client, err := NewHTTPGitHubClient(GitHubConfig{Token: "offline-tok"})
	if err != nil {
		t.Fatalf("valid config error = %v", err)
	}
	if client == nil {
		t.Fatal("expected non-nil client")
	}
}

func TestGitHubClientHasNoMergeMethod(t *testing.T) {
	// Enforce the structural safety invariant: neither GitHubClient nor HTTPGitHubClient
	// exposes any merge operation.
	var ifacePtr *GitHubClient
	ifaceType := reflect.TypeOf(ifacePtr).Elem()
	for i := 0; i < ifaceType.NumMethod(); i++ {
		name := strings.ToLower(ifaceType.Method(i).Name)
		if strings.Contains(name, "merge") {
			t.Errorf("GitHubClient interface must never expose merge method: found %q", ifaceType.Method(i).Name)
		}
	}

	implType := reflect.TypeOf(&HTTPGitHubClient{})
	for i := 0; i < implType.NumMethod(); i++ {
		name := strings.ToLower(implType.Method(i).Name)
		if strings.Contains(name, "merge") {
			t.Errorf("HTTPGitHubClient must never expose merge method: found %q", implType.Method(i).Name)
		}
	}
}

func TestHTTPGitHubClientCreatePullRequestSuccess(t *testing.T) {
	const testToken = "offline-gh-token-001"

	var (
		capturedMethod string
		capturedPath   string
		capturedAuth   string
		capturedAccept string
		capturedBody   map[string]any
	)

	srv := newOfflineGitHubServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedAuth = r.Header.Get("Authorization")
		capturedAccept = r.Header.Get("Accept")
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Errorf("decode request body: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{
			"number": 42,
			"html_url": "https://github.com/g-latam/fragua/pull/42",
			"state": "open",
			"draft": false,
			"head": {
				"ref": "feat/sh0-10-fix",
				"sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			},
			"base": {
				"ref": "main"
			}
		}`))
	}))

	client, err := NewHTTPGitHubClient(GitHubConfig{
		BaseURL:    srv.URL,
		Token:      testToken,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPGitHubClient() error: %v", err)
	}

	pr, err := client.CreatePullRequest(context.Background(), CreatePRRequest{
		Owner: "g-latam",
		Repo:  "fragua",
		Title: "feat: implement bounded fix",
		Body:  "Redacted diff summary.",
		Head:  "feat/sh0-10-fix",
		Base:  "main",
	})
	if err != nil {
		t.Fatalf("CreatePullRequest() error: %v", err)
	}

	if capturedMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", capturedMethod)
	}
	if capturedPath != "/repos/g-latam/fragua/pulls" {
		t.Errorf("path = %q, want /repos/g-latam/fragua/pulls", capturedPath)
	}
	if capturedAuth != "Bearer "+testToken {
		t.Errorf("Authorization = %q, want Bearer token", capturedAuth)
	}
	if capturedAccept != "application/vnd.github+json" {
		t.Errorf("Accept = %q, want application/vnd.github+json", capturedAccept)
	}
	if capturedBody["head"] != "feat/sh0-10-fix" || capturedBody["base"] != "main" {
		t.Errorf("unexpected body: %#v", capturedBody)
	}

	if pr.Number != 42 || pr.URL != "https://github.com/g-latam/fragua/pull/42" || pr.State != "open" {
		t.Errorf("unexpected PR ref: %+v", pr)
	}
	if pr.HeadBranch != "feat/sh0-10-fix" || pr.HeadSHA != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || pr.BaseBranch != "main" {
		t.Errorf("unexpected PR branch/SHA metadata: %+v", pr)
	}
}

func TestHTTPGitHubClientCreatePullRequestRejectsProtectedHead(t *testing.T) {
	hits := 0
	srv := newOfflineGitHubServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusCreated)
	}))

	client, err := NewHTTPGitHubClient(GitHubConfig{
		BaseURL:    srv.URL,
		Token:      "offline-tok",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPGitHubClient() error: %v", err)
	}

	protected := []string{
		"main", "master", "MAIN",
		"refs/heads/main", "refs/heads/master", "refs/heads/MAIN",
		"release/v1.0", "release/2026-12", "RELEASE/hotfix",
		"refs/heads/release/v1.0", "refs/heads/RELEASE/v2",
	}
	for _, head := range protected {
		_, err := client.CreatePullRequest(context.Background(), CreatePRRequest{
			Owner: "g-latam",
			Repo:  "fragua",
			Title: "bad pr",
			Head:  head,
			Base:  "release",
		})
		if !errors.Is(err, ErrProtectedBranchForbidden) {
			t.Errorf("CreatePullRequest(head=%q) error = %v, want ErrProtectedBranchForbidden", head, err)
		}
	}
	if hits != 0 {
		t.Errorf("HTTP server received %d calls for protected branches, want 0", hits)
	}
}

func TestHTTPGitHubClientGetCommitChecksSuccess(t *testing.T) {
	const targetSHA = "0123456789abcdef0123456789abcdef01234567"

	var capturedMethod, capturedPath, capturedPerPage string
	srv := newOfflineGitHubServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedPerPage = r.URL.Query().Get("per_page")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"total_count": 2,
			"check_runs": [
				{
					"id": 101,
					"name": "go-test",
					"status": "completed",
					"conclusion": "success",
					"html_url": "https://github.com/g-latam/fragua/runs/101",
					"head_sha": "` + targetSHA + `"
				},
				{
					"id": 102,
					"name": "go-vet",
					"status": "completed",
					"conclusion": "skipped",
					"html_url": "https://github.com/g-latam/fragua/runs/102",
					"head_sha": "` + targetSHA + `"
				}
			]
		}`))
	}))

	client, err := NewHTTPGitHubClient(GitHubConfig{
		BaseURL:    srv.URL,
		Token:      "offline-tok",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPGitHubClient() error: %v", err)
	}

	checks, err := client.GetCommitChecks(context.Background(), "g-latam", "fragua", targetSHA)
	if err != nil {
		t.Fatalf("GetCommitChecks() error: %v", err)
	}

	if capturedMethod != http.MethodGet {
		t.Errorf("method = %q, want GET", capturedMethod)
	}
	wantPath := "/repos/g-latam/fragua/commits/" + targetSHA + "/check-runs"
	if capturedPath != wantPath {
		t.Errorf("path = %q, want %q", capturedPath, wantPath)
	}
	if capturedPerPage != "100" {
		t.Errorf("query per_page = %q, want %q", capturedPerPage, "100")
	}
	if checks.TotalCount != 2 || len(checks.CheckRuns) != 2 || checks.HeadSHA != targetSHA {
		t.Fatalf("unexpected checks: %+v", checks)
	}
	if checks.CheckRuns[0].Name != "go-test" || checks.CheckRuns[0].Conclusion != "success" {
		t.Errorf("unexpected check[0]: %+v", checks.CheckRuns[0])
	}
}

func TestHTTPGitHubClientGetCommitChecksRejectsSHAMismatch(t *testing.T) {
	const requestedSHA = "1111111111111111111111111111111111111111"
	const wrongSHA = "2222222222222222222222222222222222222222"

	cases := []struct {
		name string
		body string
	}{
		{
			name: "mismatched head_sha",
			body: `{"total_count":1,"check_runs":[{"id":1,"name":"ci","status":"completed","conclusion":"success","html_url":"https://github.com/a/b/runs/1","head_sha":"` + wrongSHA + `"}]}`,
		},
		{
			name: "empty head_sha",
			body: `{"total_count":1,"check_runs":[{"id":1,"name":"ci","status":"completed","conclusion":"success","html_url":"https://github.com/a/b/runs/1","head_sha":""}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newOfflineGitHubServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			client, err := NewHTTPGitHubClient(GitHubConfig{
				BaseURL:    srv.URL,
				Token:      "offline-tok",
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewHTTPGitHubClient() error: %v", err)
			}

			_, err = client.GetCommitChecks(context.Background(), "g-latam", "fragua", requestedSHA)
			if !errors.Is(err, ErrCheckSHAMismatch) {
				t.Fatalf("GetCommitChecks() error = %v, want ErrCheckSHAMismatch", err)
			}
		})
	}
}

func TestHTTPGitHubClientErrorMappingAndNoSecretReflection(t *testing.T) {
	const secretToken = "ghp_secretTokenMustNeverBeReflected99999"
	const sensitiveBodyMarker = "SENSITIVE_SERVER_DIAGNOSTIC_BODY_XYZ"
	const sha = "abcdef0123456789abcdef0123456789abcdef01"

	cases := []struct {
		name       string
		statusCode int
		headers    map[string]string
		body       string
		wantErr    error
	}{
		{
			name:       "HTTP 401 unauthorized never reflects token or body",
			statusCode: http.StatusUnauthorized,
			body:       `{"message":"bad credentials ` + secretToken + ` ` + sensitiveBodyMarker + `"}`,
			wantErr:    ErrGitHubAuth,
		},
		{
			name:       "HTTP 403 forbidden never reflects token or body",
			statusCode: http.StatusForbidden,
			body:       `{"message":"forbidden for ` + secretToken + ` ` + sensitiveBodyMarker + `"}`,
			wantErr:    ErrGitHubAuth,
		},
		{
			name:       "HTTP 429 rate limit",
			statusCode: http.StatusTooManyRequests,
			headers:    map[string]string{"Retry-After": "30"},
			body:       `{"message":"rate limit exceeded ` + sensitiveBodyMarker + `"}`,
			wantErr:    ErrGitHubRateLimited,
		},
		{
			name:       "HTTP 502 server error",
			statusCode: http.StatusBadGateway,
			body:       `bad gateway ` + sensitiveBodyMarker,
			wantErr:    ErrGitHubUnavailable,
		},
		{
			name:       "HTTP 200 malformed JSON",
			statusCode: http.StatusOK,
			body:       `{not-valid-json`,
			wantErr:    ErrGitHubUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run("CreatePullRequest/"+tc.name, func(t *testing.T) {
			srv := newOfflineGitHubServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			client, err := NewHTTPGitHubClient(GitHubConfig{
				BaseURL:    srv.URL,
				Token:      secretToken,
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewHTTPGitHubClient() error: %v", err)
			}

			_, err = client.CreatePullRequest(context.Background(), CreatePRRequest{
				Owner: "g-latam",
				Repo:  "fragua",
				Title: "test pr",
				Head:  "feat/test",
				Base:  "main",
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), secretToken) {
				t.Errorf("error leaked token: %q", err.Error())
			}
			if strings.Contains(err.Error(), sensitiveBodyMarker) {
				t.Errorf("error reflected raw response body: %q", err.Error())
			}
		})

		t.Run("GetCommitChecks/"+tc.name, func(t *testing.T) {
			srv := newOfflineGitHubServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			client, err := NewHTTPGitHubClient(GitHubConfig{
				BaseURL:    srv.URL,
				Token:      secretToken,
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewHTTPGitHubClient() error: %v", err)
			}

			_, err = client.GetCommitChecks(context.Background(), "g-latam", "fragua", sha)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), secretToken) {
				t.Errorf("error leaked token: %q", err.Error())
			}
			if strings.Contains(err.Error(), sensitiveBodyMarker) {
				t.Errorf("error reflected raw response body: %q", err.Error())
			}
		})
	}
}

func TestHTTPGitHubClientTimeout(t *testing.T) {
	srv := newOfflineGitHubServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))

	client, err := NewHTTPGitHubClient(GitHubConfig{
		BaseURL:    srv.URL,
		Token:      "offline-tok",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPGitHubClient() error: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	_, err = client.GetCommitChecks(ctx, "g-latam", "fragua", "abcdef0123456789abcdef0123456789abcdef01")
	if !errors.Is(err, ErrGitHubUnavailable) {
		t.Fatalf("timeout error = %v, want ErrGitHubUnavailable", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout error = %v, want errors.Is(_, context.DeadlineExceeded)", err)
	}

	cancelCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	_, err = client.GetCommitChecks(cancelCtx, "g-latam", "fragua", "abcdef0123456789abcdef0123456789abcdef01")
	if !errors.Is(err, ErrGitHubUnavailable) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v, want ErrGitHubUnavailable wrapping context.Canceled", err)
	}
}
