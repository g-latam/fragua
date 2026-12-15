package model

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestSentinelErrorsAreDistinct(t *testing.T) {
	sentinels := []error{
		ErrRateLimited,
		ErrTimeout,
		ErrBudgetExceeded,
		ErrInvalidToolCall,
		ErrSecretDetected,
		ErrProviderUnavailable,
		ErrAuthFailed,
		ErrInvalidRequest,
	}

	for i, a := range sentinels {
		if a == nil {
			t.Fatalf("sentinel[%d] must not be nil", i)
		}
		if a.Error() == "" {
			t.Fatalf("sentinel[%d] must have non-empty message", i)
		}
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Errorf("sentinel[%d] (%v) must not match sentinel[%d] (%v)", i, a, j, b)
			}
		}
	}
}

func TestRoleValid(t *testing.T) {
	tests := []struct {
		role Role
		want bool
	}{
		{RoleSystem, true},
		{RoleUser, true},
		{RoleAssistant, true},
		{RoleTool, true},
		{Role(""), false},
		{Role("admin"), false},
	}

	for _, tc := range tests {
		if got := tc.role.Valid(); got != tc.want {
			t.Errorf("Role(%q).Valid() = %v, want %v", tc.role, got, tc.want)
		}
	}
}

func TestUsageAndCostHelpers(t *testing.T) {
	u := Usage{InputTokens: 1200, OutputTokens: 350}
	if got := u.TotalTokens(); got != 1550 {
		t.Errorf("Usage.TotalTokens() = %d, want 1550", got)
	}

	c := CostUSD(0.0125)
	if got := c.String(); got != "$0.012500" {
		t.Errorf("CostUSD.String() = %q, want %q", got, "$0.012500")
	}
}

func TestResponseAsMessage(t *testing.T) {
	resp := Response{
		ID:       "resp-1",
		Provider: "mock",
		Model:    "gpt-5-mini",
		Content:  "Inspecting file",
		ToolCalls: []ToolCall{
			{
				ID:        "call-1",
				Name:      "read_file",
				Arguments: json.RawMessage(`{"path":"README.md"}`),
			},
		},
		FinishReason: FinishToolCalls,
	}

	msg := resp.AsMessage()
	if msg.Role != RoleAssistant {
		t.Errorf("AsMessage().Role = %q, want %q", msg.Role, RoleAssistant)
	}
	if msg.Content != resp.Content {
		t.Errorf("AsMessage().Content = %q, want %q", msg.Content, resp.Content)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].ID != "call-1" {
		t.Fatalf("AsMessage().ToolCalls = %+v, want 1 call with ID call-1", msg.ToolCalls)
	}
	// Mutating returned slice must not mutate original response.
	msg.ToolCalls[0].Name = "mutated"
	if resp.ToolCalls[0].Name != "read_file" {
		t.Errorf("AsMessage() shared ToolCalls backing array with Response")
	}
}

func TestRequestValidate(t *testing.T) {
	validTemp := 0.2
	negTemp := -0.1
	highTemp := 2.5

	validTool := ToolDefinition{
		Name:        "read_file",
		Description: "Read a file in the workspace",
		Parameters: map[string]ToolParamSchema{
			"path": {Type: ParamTypeString, Required: true},
			"tags": {Type: ParamTypeArray, Items: &ToolParamSchema{Type: ParamTypeString}},
		},
	}

	tests := []struct {
		name    string
		req     Request
		wantErr error
	}{
		{
			name: "valid request with tools",
			req: Request{
				Model: "gpt-5-mini",
				Messages: []Message{
					{Role: RoleSystem, Content: "You are a coding assistant."},
					{Role: RoleUser, Content: "Read README.md"},
				},
				Tools:           []ToolDefinition{validTool},
				MaxOutputTokens: 1024,
				Temperature:     &validTemp,
			},
			wantErr: nil,
		},
		{
			name:    "empty messages rejected",
			req:     Request{Model: "gpt-5-mini"},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "invalid role rejected",
			req: Request{
				Messages: []Message{{Role: Role("root"), Content: "hi"}},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "tool message without tool_call_id rejected",
			req: Request{
				Messages: []Message{{Role: RoleTool, Content: "ok"}},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "negative max output tokens rejected",
			req: Request{
				Messages:        []Message{{Role: RoleUser, Content: "hi"}},
				MaxOutputTokens: -1,
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "negative temperature rejected",
			req: Request{
				Messages:    []Message{{Role: RoleUser, Content: "hi"}},
				Temperature: &negTemp,
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "temperature above 2 rejected",
			req: Request{
				Messages:    []Message{{Role: RoleUser, Content: "hi"}},
				Temperature: &highTemp,
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "duplicate tool definition rejected",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: "hi"}},
				Tools:    []ToolDefinition{validTool, validTool},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "tool with empty name rejected",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: "hi"}},
				Tools:    []ToolDefinition{{Name: ""}},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "tool with unsupported param type rejected",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: "hi"}},
				Tools: []ToolDefinition{
					{
						Name: "bad_tool",
						Parameters: map[string]ToolParamSchema{
							"x": {Type: "object"},
						},
					},
				},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "tool with invalid array item type rejected",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: "hi"}},
				Tools: []ToolDefinition{
					{
						Name: "bad_array_tool",
						Parameters: map[string]ToolParamSchema{
							"items": {
								Type:  ParamTypeArray,
								Items: &ToolParamSchema{Type: "map"},
							},
						},
					},
				},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "tool with empty param key rejected",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: "hi"}},
				Tools: []ToolDefinition{
					{
						Name: "empty_param_key",
						Parameters: map[string]ToolParamSchema{
							"": {Type: ParamTypeString},
						},
					},
				},
			},
			wantErr: ErrInvalidRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("Validate() unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Validate() error = %v, want errors.Is(_, %v)", err, tc.wantErr)
			}
		})
	}
}
