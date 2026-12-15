package openai

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/model"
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
	return pipeAddr("openai.offline.test")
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

// newOfflineHTTPTestServer starts a real net/http/httptest.Server over an in-memory
// net.Pipe listener so tests exercise full HTTP/1.1 wire framing while remaining
// 100% offline and functional inside airgapped sandboxes.
func newOfflineHTTPTestServer(t *testing.T, handler http.Handler) *httptest.Server {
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

func TestNewAdapterValidation(t *testing.T) {
	if _, err := NewAdapter(Config{}); !errors.Is(err, model.ErrInvalidRequest) {
		t.Fatalf("NewAdapter(empty) error = %v, want ErrInvalidRequest", err)
	}
	if _, err := NewAdapter(Config{APIKey: "test-key", BaseURL: "ftp://invalid.local"}); !errors.Is(err, model.ErrInvalidRequest) {
		t.Fatalf("NewAdapter(bad scheme) error = %v, want ErrInvalidRequest", err)
	}

	adapter, err := NewAdapter(Config{APIKey: "test-key", Model: "gpt-5-mini"})
	if err != nil {
		t.Fatalf("NewAdapter(valid) unexpected error: %v", err)
	}
	if adapter.Name() != "openai" {
		t.Errorf("Name() = %q, want %q", adapter.Name(), "openai")
	}
}

func TestAdapterCompleteTextAndUsageExtraction(t *testing.T) {
	const testKey = "test-openai-key-offline-only"
	temp := 0.1

	var capturedAuth string
	var capturedOrg string
	var capturedPath string
	var capturedBody map[string]any

	srv := newOfflineHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuth = r.Header.Get("Authorization")
		capturedOrg = r.Header.Get("OpenAI-Organization")
		capturedPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Errorf("decode request body: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "chatcmpl-001",
			"model": "gpt-5-mini",
			"choices": [{
				"index": 0,
				"message": {
					"role": "assistant",
					"content": "Fixed the failing unit test."
				},
				"finish_reason": "stop"
			}],
			"usage": {
				"prompt_tokens": 420,
				"completion_tokens": 85,
				"total_tokens": 505
			}
		}`))
	}))

	adapter, err := NewAdapter(Config{
		BaseURL:      srv.URL,
		APIKey:       testKey,
		Model:        "gpt-5-mini",
		Organization: "org-pilot",
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAdapter() error: %v", err)
	}

	resp, err := adapter.Complete(context.Background(), model.Request{
		Messages: []model.Message{
			{Role: model.RoleSystem, Content: "Be concise."},
			{Role: model.RoleUser, Content: "Summarize the fix."},
		},
		MaxOutputTokens: 256,
		Temperature:     &temp,
	})
	if err != nil {
		t.Fatalf("Complete() error: %v", err)
	}

	if capturedPath != "/chat/completions" {
		t.Errorf("request path = %q, want /chat/completions", capturedPath)
	}
	if capturedAuth != "Bearer "+testKey {
		t.Errorf("Authorization header = %q, want Bearer token", capturedAuth)
	}
	if capturedOrg != "org-pilot" {
		t.Errorf("OpenAI-Organization header = %q, want org-pilot", capturedOrg)
	}
	if capturedBody["model"] != "gpt-5-mini" {
		t.Errorf("payload model = %v, want gpt-5-mini", capturedBody["model"])
	}
	if capturedBody["max_completion_tokens"] != float64(256) {
		t.Errorf("payload max_completion_tokens = %v, want 256", capturedBody["max_completion_tokens"])
	}

	if resp.ID != "chatcmpl-001" || resp.Provider != "openai" || resp.Model != "gpt-5-mini" {
		t.Errorf("unexpected response metadata: %+v", resp)
	}
	if resp.Content != "Fixed the failing unit test." {
		t.Errorf("Content = %q", resp.Content)
	}
	if resp.FinishReason != model.FinishStop {
		t.Errorf("FinishReason = %q, want %q", resp.FinishReason, model.FinishStop)
	}
	if resp.Usage.InputTokens != 420 || resp.Usage.OutputTokens != 85 {
		t.Errorf("Usage = %+v, want {420 85}", resp.Usage)
	}
}

func TestAdapterCompleteStructuredToolsAndToolCalls(t *testing.T) {
	var capturedPayload map[string]any

	srv := newOfflineHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&capturedPayload); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "chatcmpl-tool-1",
			"model": "gpt-5-mini",
			"choices": [{
				"index": 0,
				"message": {
					"role": "assistant",
					"content": null,
					"tool_calls": [{
						"id": "call_abc123",
						"type": "function",
						"function": {
							"name": "read_file",
							"arguments": "{\"path\":\"src/app.ts\",\"max_lines\":50}"
						}
					}]
				},
				"finish_reason": "tool_calls"
			}],
			"usage": {
				"prompt_tokens": 300,
				"completion_tokens": 40
			}
		}`))
	}))

	adapter, err := NewAdapter(Config{
		BaseURL:    srv.URL,
		APIKey:     "test-key",
		Model:      "gpt-5-mini",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAdapter() error: %v", err)
	}

	req := model.Request{
		Messages: []model.Message{
			{Role: model.RoleUser, Content: "Inspect src/app.ts"},
			{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{
					{ID: "call_prev", Name: "list_files", Arguments: json.RawMessage(`{}`)},
				},
			},
			{Role: model.RoleTool, ToolCallID: "call_prev", Content: "src/app.ts"},
		},
		Tools: []model.ToolDefinition{
			{
				Name:        "read_file",
				Description: "Read a workspace file",
				Parameters: map[string]model.ToolParamSchema{
					"path":      {Type: model.ParamTypeString, Description: "Relative path", Required: true},
					"max_lines": {Type: model.ParamTypeInteger, Description: "Line cap"},
					"tags": {
						Type:  model.ParamTypeArray,
						Items: &model.ToolParamSchema{Type: model.ParamTypeString},
					},
				},
			},
		},
	}

	resp, err := adapter.Complete(context.Background(), req)
	if err != nil {
		t.Fatalf("Complete() error: %v", err)
	}

	toolsRaw, ok := capturedPayload["tools"].([]any)
	if !ok || len(toolsRaw) != 1 {
		t.Fatalf("serialized tools = %#v, want 1 tool", capturedPayload["tools"])
	}
	toolObj := toolsRaw[0].(map[string]any)
	fnObj := toolObj["function"].(map[string]any)
	paramsObj := fnObj["parameters"].(map[string]any)
	if paramsObj["additionalProperties"] != false {
		t.Errorf("parameters.additionalProperties = %v, want false", paramsObj["additionalProperties"])
	}

	if resp.FinishReason != model.FinishToolCalls {
		t.Errorf("FinishReason = %q, want %q", resp.FinishReason, model.FinishToolCalls)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("len(ToolCalls) = %d, want 1", len(resp.ToolCalls))
	}
	tc := resp.ToolCalls[0]
	if tc.ID != "call_abc123" || tc.Name != "read_file" {
		t.Errorf("unexpected ToolCall: %+v", tc)
	}
	if err := model.ValidateToolCalls(resp.ToolCalls, req.Tools); err != nil {
		t.Errorf("ValidateToolCalls() rejected valid adapter output: %v", err)
	}
}

func TestAdapterErrorMapping(t *testing.T) {
	const secretKey = "offline-secret-key-must-never-leak"

	tests := []struct {
		name       string
		statusCode int
		headers    map[string]string
		body       string
		wantErr    error
	}{
		{
			name:       "HTTP 429 maps to ErrRateLimited",
			statusCode: http.StatusTooManyRequests,
			headers:    map[string]string{"Retry-After": "12"},
			body:       `{"error":{"message":"rate limit reached"}}`,
			wantErr:    model.ErrRateLimited,
		},
		{
			name:       "HTTP 500 maps to ErrProviderUnavailable",
			statusCode: http.StatusInternalServerError,
			body:       `{"error":{"message":"internal error"}}`,
			wantErr:    model.ErrProviderUnavailable,
		},
		{
			name:       "HTTP 503 maps to ErrProviderUnavailable",
			statusCode: http.StatusServiceUnavailable,
			body:       `service unavailable`,
			wantErr:    model.ErrProviderUnavailable,
		},
		{
			name:       "HTTP 400 maps to ErrInvalidRequest",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"invalid parameter"}}`,
			wantErr:    model.ErrInvalidRequest,
		},
		{
			name:       "HTTP 401 maps to ErrAuthFailed and ErrProviderUnavailable without leaking key",
			statusCode: http.StatusUnauthorized,
			body:       `{"error":{"message":"incorrect key ` + secretKey + `"}}`,
			wantErr:    model.ErrAuthFailed,
		},
		{
			name:       "HTTP 403 maps to ErrAuthFailed without leaking key",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"message":"revoked key ` + secretKey + `"}}`,
			wantErr:    model.ErrAuthFailed,
		},
		{
			name:       "HTTP 200 with malformed JSON maps to ErrProviderUnavailable",
			statusCode: http.StatusOK,
			body:       `{not-valid-json`,
			wantErr:    model.ErrProviderUnavailable,
		},
		{
			name:       "HTTP 200 with empty choices maps to ErrProviderUnavailable",
			statusCode: http.StatusOK,
			body:       `{"id":"x","model":"gpt-5-mini","choices":[]}`,
			wantErr:    model.ErrProviderUnavailable,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newOfflineHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))

			adapter, err := NewAdapter(Config{
				BaseURL:    srv.URL,
				APIKey:     secretKey,
				Model:      "gpt-5-mini",
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewAdapter() error: %v", err)
			}

			_, err = adapter.Complete(context.Background(), model.Request{
				Messages: []model.Message{{Role: model.RoleUser, Content: "hello"}},
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Complete() error = %v, want errors.Is(_, %v)", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), secretKey) {
				t.Errorf("error message leaked API key: %q", err.Error())
			}
		})
	}
}

func TestAdapterContextTimeoutMapsToErrTimeout(t *testing.T) {
	srv := newOfflineHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))

	adapter, err := NewAdapter(Config{
		BaseURL:    srv.URL,
		APIKey:     "test-key",
		Model:      "gpt-5-mini",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAdapter() error: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	_, err = adapter.Complete(ctx, model.Request{
		Messages: []model.Message{{Role: model.RoleUser, Content: "slow call"}},
	})
	if !errors.Is(err, model.ErrTimeout) {
		t.Fatalf("Complete(timeout) error = %v, want ErrTimeout", err)
	}
}

func TestGuardedClientWithOpenAIAdapterOfflineIntegration(t *testing.T) {
	serverHits := 0
	srv := newOfflineHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "chatcmpl-int-1",
			"model": "gpt-5-mini",
			"choices": [{
				"index": 0,
				"message": {
					"role": "assistant",
					"content": "Ready to inspect."
				},
				"finish_reason": "stop"
			}],
			"usage": {
				"prompt_tokens": 100000,
				"completion_tokens": 50000
			}
		}`))
	}))

	adapter, err := NewAdapter(Config{
		BaseURL:    srv.URL,
		APIKey:     "offline-test-key",
		Model:      "gpt-5-mini",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAdapter() error: %v", err)
	}

	pricing := model.PricingTable{
		"gpt-5-mini": {InputPerMillionUSD: 0.25, OutputPerMillionUSD: 2.00},
	}
	ledger, err := model.NewLedger(model.DefaultBudgetPolicy(), pricing)
	if err != nil {
		t.Fatalf("NewLedger() error: %v", err)
	}
	client, err := model.NewGuardedClient(adapter, ledger)
	if err != nil {
		t.Fatalf("NewGuardedClient() error: %v", err)
	}

	// 1. Secret blocked before reaching httptest server.
	fakeToken := "ghp_" + "0123456789abcdefABCDEF0123456789abcd"
	if _, err := client.Complete(context.Background(), model.Request{
		Model:    "gpt-5-mini",
		Messages: []model.Message{{Role: model.RoleUser, Content: fakeToken}},
	}); !errors.Is(err, model.ErrSecretDetected) {
		t.Fatalf("secret call error = %v, want ErrSecretDetected", err)
	}
	if serverHits != 0 {
		t.Fatalf("serverHits = %d after secret block, want 0", serverHits)
	}

	// 2. Clean request succeeds through OpenAI adapter and accounts cost ($0.025 + $0.10 = $0.125).
	resp, err := client.Complete(context.Background(), model.Request{
		Model:    "gpt-5-mini",
		Messages: []model.Message{{Role: model.RoleUser, Content: "Hello"}},
	})
	if err != nil {
		t.Fatalf("clean call error: %v", err)
	}
	if serverHits != 1 {
		t.Fatalf("serverHits = %d, want 1", serverHits)
	}
	if math.Abs(float64(resp.Cost)-0.125) > 1e-9 {
		t.Errorf("resp.Cost = %v, want 0.125", resp.Cost)
	}
}
