package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

// Typed sentinel errors returned across provider adapters, guards, and budget accounting.
var (
	ErrRateLimited         = errors.New("model: rate limited")
	ErrTimeout             = errors.New("model: timeout")
	ErrBudgetExceeded      = errors.New("model: budget exceeded")
	ErrInvalidToolCall     = errors.New("model: invalid tool call")
	ErrSecretDetected      = errors.New("model: secret detected in outbound request")
	ErrProviderUnavailable = errors.New("model: provider unavailable")
	ErrAuthFailed          = errors.New("model: authentication or authorization failed")
	ErrInvalidRequest      = errors.New("model: invalid request")
)

// Provider is the provider-agnostic contract that every model adapter must satisfy.
type Provider interface {
	Name() string
	Complete(ctx context.Context, req Request) (Response, error)
}

// Role identifies the speaker of a message in a model conversation.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Valid reports whether r is one of the supported conversation roles.
func (r Role) Valid() bool {
	switch r {
	case RoleSystem, RoleUser, RoleAssistant, RoleTool:
		return true
	default:
		return false
	}
}

// FinishReason indicates why the provider stopped generating tokens.
type FinishReason string

const (
	FinishStop          FinishReason = "stop"
	FinishToolCalls     FinishReason = "tool_calls"
	FinishLength        FinishReason = "length"
	FinishContentFilter FinishReason = "content_filter"
	FinishError         FinishReason = "error"
)

// Supported parameter schema types enforced by tool-call validation.
const (
	ParamTypeString  = "string"
	ParamTypeInteger = "integer"
	ParamTypeBoolean = "boolean"
	ParamTypeArray   = "array"
)

// CostUSD represents a monetary cost denominated in US dollars.
type CostUSD float64

// String formats CostUSD with six decimal places for deterministic accounting logs.
func (c CostUSD) String() string {
	return fmt.Sprintf("$%.6f", float64(c))
}

// Usage captures token counts reported by a model completion.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// TotalTokens returns the combined input and output token count.
func (u Usage) TotalTokens() int {
	return u.InputTokens + u.OutputTokens
}

// ToolParamSchema defines a typed parameter accepted by a local tool.
type ToolParamSchema struct {
	Type        string           `json:"type"`
	Description string           `json:"description,omitempty"`
	Required    bool             `json:"required,omitempty"`
	Items       *ToolParamSchema `json:"items,omitempty"`
	Enum        []string         `json:"enum,omitempty"`
}

// Validate checks that the parameter schema uses supported primitive or array types.
func (s ToolParamSchema) Validate() error {
	switch s.Type {
	case ParamTypeString, ParamTypeInteger, ParamTypeBoolean:
		if s.Items != nil {
			return fmt.Errorf("%w: items is only valid for array parameter types", ErrInvalidRequest)
		}
		return nil
	case ParamTypeArray:
		if s.Items != nil {
			if err := s.Items.Validate(); err != nil {
				return fmt.Errorf("invalid array item schema: %w", err)
			}
		}
		return nil
	default:
		return fmt.Errorf("%w: unsupported parameter type %q", ErrInvalidRequest, s.Type)
	}
}

// ToolDefinition declares an allowlisted local tool exposed to the model.
type ToolDefinition struct {
	Name        string                     `json:"name"`
	Description string                     `json:"description,omitempty"`
	Parameters  map[string]ToolParamSchema `json:"parameters,omitempty"`
}

// Validate checks that the tool definition has a non-empty name and valid parameter schemas.
func (t ToolDefinition) Validate() error {
	if strings.TrimSpace(t.Name) == "" {
		return fmt.Errorf("%w: tool name must not be empty", ErrInvalidRequest)
	}
	for paramName, schema := range t.Parameters {
		if strings.TrimSpace(paramName) == "" {
			return fmt.Errorf("%w: tool %q contains an empty parameter name", ErrInvalidRequest, t.Name)
		}
		if err := schema.Validate(); err != nil {
			return fmt.Errorf("tool %q parameter %q: %w", t.Name, paramName, err)
		}
	}
	return nil
}

// ToolCall is a structured tool invocation proposed by a model.
// Models have zero direct authority: every ToolCall must pass ValidateToolCalls before execution.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Message is a single turn in a conversation sent to or returned from a Provider.
type Message struct {
	Role       Role       `json:"role"`
	Content    string     `json:"content,omitempty"`
	Name       string     `json:"name,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

// Request is the provider-agnostic input to Provider.Complete.
type Request struct {
	Model           string            `json:"model,omitempty"`
	Messages        []Message         `json:"messages"`
	Tools           []ToolDefinition  `json:"tools,omitempty"`
	MaxOutputTokens int               `json:"max_output_tokens,omitempty"`
	Temperature     *float64          `json:"temperature,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
}

// Validate verifies structural invariants on Request before egress or provider dispatch.
func (r Request) Validate() error {
	if len(r.Messages) == 0 {
		return fmt.Errorf("%w: request must contain at least one message", ErrInvalidRequest)
	}

	for i, msg := range r.Messages {
		if !msg.Role.Valid() {
			return fmt.Errorf("%w: message[%d] has invalid role %q", ErrInvalidRequest, i, msg.Role)
		}
		if msg.Role == RoleTool && strings.TrimSpace(msg.ToolCallID) == "" {
			return fmt.Errorf("%w: message[%d] with role tool requires tool_call_id", ErrInvalidRequest, i)
		}
	}

	if r.MaxOutputTokens < 0 {
		return fmt.Errorf("%w: max_output_tokens must be >= 0", ErrInvalidRequest)
	}

	if r.Temperature != nil {
		t := *r.Temperature
		if math.IsNaN(t) || math.IsInf(t, 0) || t < 0 || t > 2 {
			return fmt.Errorf("%w: temperature must be between 0 and 2", ErrInvalidRequest)
		}
	}

	seenTools := make(map[string]struct{}, len(r.Tools))
	for _, tool := range r.Tools {
		if err := tool.Validate(); err != nil {
			return err
		}
		if _, exists := seenTools[tool.Name]; exists {
			return fmt.Errorf("%w: duplicate tool definition %q", ErrInvalidRequest, tool.Name)
		}
		seenTools[tool.Name] = struct{}{}
	}

	return nil
}

// Response is the provider-agnostic output returned by Provider.Complete.
type Response struct {
	ID           string       `json:"id"`
	Provider     string       `json:"provider"`
	Model        string       `json:"model"`
	Content      string       `json:"content,omitempty"`
	ToolCalls    []ToolCall   `json:"tool_calls,omitempty"`
	Usage        Usage        `json:"usage"`
	Cost         CostUSD      `json:"cost_usd"`
	FinishReason FinishReason `json:"finish_reason"`
}

// AsMessage converts the response into an assistant Message suitable for appending to a conversation.
func (r Response) AsMessage() Message {
	var calls []ToolCall
	if len(r.ToolCalls) > 0 {
		calls = make([]ToolCall, len(r.ToolCalls))
		for i, c := range r.ToolCalls {
			var argsCopy json.RawMessage
			if len(c.Arguments) > 0 {
				argsCopy = make(json.RawMessage, len(c.Arguments))
				copy(argsCopy, c.Arguments)
			}
			calls[i] = ToolCall{
				ID:        c.ID,
				Name:      c.Name,
				Arguments: argsCopy,
			}
		}
	}
	return Message{
		Role:      RoleAssistant,
		Content:   r.Content,
		ToolCalls: calls,
	}
}
