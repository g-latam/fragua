package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/g-latam/fragua/internal/model"
)

const (
	// DefaultBaseURL is the OpenAI Chat Completions API base URL.
	DefaultBaseURL = "https://api.openai.com/v1"
	// DefaultHTTPTimeout caps outbound HTTP calls when no custom HTTPClient is provided.
	DefaultHTTPTimeout = 60 * time.Second
	maxResponseBytes   = 4 << 20 // 4 MiB safety cap on API response bodies
)

// Config configures the replaceable OpenAI Chat Completions HTTP adapter.
type Config struct {
	BaseURL      string
	APIKey       string
	Model        string
	Organization string
	HTTPClient   *http.Client
}

// Adapter implements model.Provider against OpenAI's Chat Completions HTTP API
// using only Go's standard library.
type Adapter struct {
	baseURL      string
	apiKey       string
	defaultModel string
	organization string
	httpClient   *http.Client
}

// NewAdapter validates cfg and constructs a replaceable OpenAI Adapter.
func NewAdapter(cfg Config) (*Adapter, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, fmt.Errorf("%w: openai api key must not be empty", model.ErrInvalidRequest)
	}

	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("%w: openai base URL must be a valid http or https URL", model.ErrInvalidRequest)
	}

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: DefaultHTTPTimeout}
	}

	return &Adapter{
		baseURL:      baseURL,
		apiKey:       cfg.APIKey,
		defaultModel: strings.TrimSpace(cfg.Model),
		organization: strings.TrimSpace(cfg.Organization),
		httpClient:   client,
	}, nil
}

// Name returns the stable provider identifier.
func (a *Adapter) Name() string {
	return "openai"
}

// Complete executes a single Chat Completions request and maps responses and errors
// into Fragua's provider-agnostic contract.
func (a *Adapter) Complete(ctx context.Context, req model.Request) (model.Response, error) {
	if err := req.Validate(); err != nil {
		return model.Response{}, err
	}

	modelName := strings.TrimSpace(req.Model)
	if modelName == "" {
		modelName = a.defaultModel
	}
	if modelName == "" {
		return model.Response{}, fmt.Errorf("%w: model name is required", model.ErrInvalidRequest)
	}

	payload := buildChatRequest(modelName, req)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return model.Response{}, fmt.Errorf("%w: marshal request: %v", model.ErrInvalidRequest, err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/chat/completions", bytes.NewReader(bodyBytes))
	if err != nil {
		return model.Response{}, fmt.Errorf("%w: build http request: %v", model.ErrInvalidRequest, err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+a.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	if a.organization != "" {
		httpReq.Header.Set("OpenAI-Organization", a.organization)
	}

	httpResp, err := a.httpClient.Do(httpReq)
	if err != nil {
		return model.Response{}, mapTransportError(ctx, err)
	}
	defer httpResp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(httpResp.Body, maxResponseBytes))
	if err != nil {
		return model.Response{}, mapTransportError(ctx, err)
	}

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return model.Response{}, mapHTTPStatusError(httpResp.StatusCode, httpResp.Header, respBytes)
	}

	var parsed chatCompletionResponse
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return model.Response{}, fmt.Errorf("%w: decode openai response: %v", model.ErrProviderUnavailable, err)
	}
	if len(parsed.Choices) == 0 {
		return model.Response{}, fmt.Errorf("%w: openai response contained no choices", model.ErrProviderUnavailable)
	}

	choice := parsed.Choices[0]
	toolCalls := make([]model.ToolCall, 0, len(choice.Message.ToolCalls))
	for _, tc := range choice.Message.ToolCalls {
		toolCalls = append(toolCalls, model.ToolCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: json.RawMessage(tc.Function.Arguments),
		})
	}

	respModel := parsed.Model
	if respModel == "" {
		respModel = modelName
	}

	return model.Response{
		ID:        parsed.ID,
		Provider:  a.Name(),
		Model:     respModel,
		Content:   choice.Message.Content,
		ToolCalls: toolCalls,
		Usage: model.Usage{
			InputTokens:  parsed.Usage.PromptTokens,
			OutputTokens: parsed.Usage.CompletionTokens,
		},
		FinishReason: mapFinishReason(choice.FinishReason),
	}, nil
}

func mapTransportError(ctx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: openai request deadline exceeded", model.ErrTimeout)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("%w: openai network timeout", model.ErrTimeout)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return context.Canceled
	}
	return fmt.Errorf("%w: openai transport error: %v", model.ErrProviderUnavailable, err)
}

func mapHTTPStatusError(status int, headers http.Header, body []byte) error {
	switch {
	case status == http.StatusTooManyRequests:
		if retryAfter := strings.TrimSpace(headers.Get("Retry-After")); retryAfter != "" {
			return fmt.Errorf("%w: openai HTTP 429 (retry-after=%s)", model.ErrRateLimited, retryAfter)
		}
		return fmt.Errorf("%w: openai HTTP 429", model.ErrRateLimited)

	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		// Never echo response body on auth errors to prevent credential reflection.
		return fmt.Errorf("%w: %w: openai authentication/authorization rejected (HTTP %d)", model.ErrAuthFailed, model.ErrProviderUnavailable, status)

	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		msg := extractAPIErrorMessage(body)
		if msg != "" {
			return fmt.Errorf("%w: openai HTTP %d: %s", model.ErrInvalidRequest, status, msg)
		}
		return fmt.Errorf("%w: openai HTTP %d", model.ErrInvalidRequest, status)

	case status >= 500 && status <= 599:
		return fmt.Errorf("%w: openai server error (HTTP %d)", model.ErrProviderUnavailable, status)

	default:
		return fmt.Errorf("%w: unexpected openai HTTP %d", model.ErrProviderUnavailable, status)
	}
}

func extractAPIErrorMessage(body []byte) string {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ""
	}
	return strings.TrimSpace(envelope.Error.Message)
}

func mapFinishReason(raw string) model.FinishReason {
	switch raw {
	case "stop":
		return model.FinishStop
	case "tool_calls":
		return model.FinishToolCalls
	case "length":
		return model.FinishLength
	case "content_filter":
		return model.FinishContentFilter
	default:
		return model.FinishReason(raw)
	}
}

// OpenAI Chat Completions wire types (private to adapter).

type chatCompletionRequest struct {
	Model               string        `json:"model"`
	Messages            []chatMessage `json:"messages"`
	Tools               []chatTool    `json:"tools,omitempty"`
	MaxCompletionTokens int           `json:"max_completion_tokens,omitempty"`
	Temperature         *float64      `json:"temperature,omitempty"`
}

type chatMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content,omitempty"`
	Name       string         `json:"name,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
}

type chatTool struct {
	Type     string           `json:"type"`
	Function chatToolFunction `json:"function"`
}

type chatToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

type chatToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function chatFunctionCall `json:"function"`
}

type chatFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatCompletionResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Role      string         `json:"role"`
			Content   string         `json:"content"`
			ToolCalls []chatToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func buildChatRequest(modelName string, req model.Request) chatCompletionRequest {
	messages := make([]chatMessage, 0, len(req.Messages))
	for _, msg := range req.Messages {
		cm := chatMessage{
			Role:       string(msg.Role),
			Content:    msg.Content,
			Name:       msg.Name,
			ToolCallID: msg.ToolCallID,
		}
		if len(msg.ToolCalls) > 0 {
			cm.ToolCalls = make([]chatToolCall, 0, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				cm.ToolCalls = append(cm.ToolCalls, chatToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: chatFunctionCall{
						Name:      tc.Name,
						Arguments: string(tc.Arguments),
					},
				})
			}
		}
		messages = append(messages, cm)
	}

	var tools []chatTool
	if len(req.Tools) > 0 {
		tools = make([]chatTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, chatTool{
				Type: "function",
				Function: chatToolFunction{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  toolParametersToJSONSchema(t.Parameters),
				},
			})
		}
	}

	return chatCompletionRequest{
		Model:               modelName,
		Messages:            messages,
		Tools:               tools,
		MaxCompletionTokens: req.MaxOutputTokens,
		Temperature:         req.Temperature,
	}
}

func toolParametersToJSONSchema(params map[string]model.ToolParamSchema) map[string]any {
	properties := make(map[string]any, len(params))
	required := make([]string, 0)

	names := make([]string, 0, len(params))
	for name := range params {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		schema := params[name]
		properties[name] = paramSchemaToJSONSchema(schema)
		if schema.Required {
			required = append(required, name)
		}
	}

	out := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

func paramSchemaToJSONSchema(s model.ToolParamSchema) map[string]any {
	obj := map[string]any{
		"type": s.Type,
	}
	if s.Description != "" {
		obj["description"] = s.Description
	}
	if len(s.Enum) > 0 {
		obj["enum"] = s.Enum
	}
	if s.Type == model.ParamTypeArray && s.Items != nil {
		obj["items"] = paramSchemaToJSONSchema(*s.Items)
	}
	return obj
}
