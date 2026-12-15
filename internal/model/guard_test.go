package model

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestScanRequestForSecretsBlocksSensitivePatterns(t *testing.T) {
	// Build synthetic test fixtures dynamically so static repository scanners
	// do not misclassify intentional negative test data as real credentials.
	fakeOpenAIKey := "sk-" + "proj-abc123DEF456ghi789JKL012"
	fakeGitHubClassic := "ghp_" + "0123456789abcdefABCDEF0123456789abcd"
	fakeGitHubPAT := "github_pat_" + "11AAAAAA00000000000000_0123456789abcdefABCDEF"
	fakeAWSAccess := "AKIA" + "IOSFODNN7EXAMPLE"
	fakeAWSSecret := "AWS_SECRET_ACCESS_KEY=" + "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	fakePEM := "-----BEGIN " + "PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcw\n-----END " + "PRIVATE KEY-----"
	fakeRSAPEM := "-----BEGIN " + "RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA1234567890\n-----END " + "RSA PRIVATE KEY-----"
	fakeBearer := "Authorization: Bearer " + "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.payload.sig"
	fakeDotEnv := "DATABASE_PASSWORD=" + "super_secret_db_pass_99"

	tests := []struct {
		name     string
		req      Request
		wantRule string
		secret   string
	}{
		{
			name: "OpenAI API key in user message",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: "Use key " + fakeOpenAIKey}},
			},
			wantRule: "openai_api_key",
			secret:   fakeOpenAIKey,
		},
		{
			name: "GitHub classic token in system message",
			req: Request{
				Messages: []Message{{Role: RoleSystem, Content: "token=" + fakeGitHubClassic}},
			},
			wantRule: "github_token",
			secret:   fakeGitHubClassic,
		},
		{
			name: "GitHub fine-grained PAT in tool output",
			req: Request{
				Messages: []Message{{Role: RoleTool, ToolCallID: "tc-1", Content: fakeGitHubPAT}},
			},
			wantRule: "github_pat",
			secret:   fakeGitHubPAT,
		},
		{
			name: "AWS access key ID in message",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: "aws id: " + fakeAWSAccess}},
			},
			wantRule: "aws_access_key_id",
			secret:   fakeAWSAccess,
		},
		{
			name: "AWS secret access key assignment",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: fakeAWSSecret}},
			},
			wantRule: "aws_secret_access_key",
			secret:   "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		},
		{
			name: "PEM private key",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: fakePEM}},
			},
			wantRule: "pem_private_key",
			secret:   "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcw",
		},
		{
			name: "RSA PEM private key",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: fakeRSAPEM}},
			},
			wantRule: "pem_private_key",
			secret:   "MIIEpAIBAAKCAQEA1234567890",
		},
		{
			name: "Bearer token in message",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: fakeBearer}},
			},
			wantRule: "bearer_token",
			secret:   "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.payload.sig",
		},
		{
			name: "dotenv secret pattern",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: "ENV dump:\n" + fakeDotEnv + "\nNODE_ENV=test"}},
			},
			wantRule: "dotenv_secret",
			secret:   "super_secret_db_pass_99",
		},
		{
			name: "secret hidden inside request metadata",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: "clean prompt"}},
				Metadata: map[string]string{"auth": fakeOpenAIKey},
			},
			wantRule: "openai_api_key",
			secret:   fakeOpenAIKey,
		},
		{
			name: "secret hidden inside assistant tool call arguments",
			req: Request{
				Messages: []Message{
					{
						Role: RoleAssistant,
						ToolCalls: []ToolCall{
							{
								ID:        "tc-9",
								Name:      "write_file",
								Arguments: json.RawMessage(`{"content":"` + fakeGitHubClassic + `"}`),
							},
						},
					},
				},
			},
			wantRule: "github_token",
			secret:   fakeGitHubClassic,
		},
		{
			name: "secret hidden inside tool definition description",
			req: Request{
				Messages: []Message{{Role: RoleUser, Content: "clean prompt"}},
				Tools: []ToolDefinition{
					{
						Name:        "helper",
						Description: "Uses " + fakeAWSAccess,
					},
				},
			},
			wantRule: "aws_access_key_id",
			secret:   fakeAWSAccess,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			findings, err := ScanRequestForSecrets(tc.req)
			if !errors.Is(err, ErrSecretDetected) {
				t.Fatalf("ScanRequestForSecrets() error = %v, want errors.Is(_, ErrSecretDetected)", err)
			}
			if len(findings) == 0 {
				t.Fatalf("ScanRequestForSecrets() returned 0 findings, want at least 1")
			}

			foundRule := false
			for _, f := range findings {
				if f.Rule == tc.wantRule {
					foundRule = true
				}
				if strings.Contains(f.Rule, tc.secret) || strings.Contains(f.Location, tc.secret) {
					t.Errorf("finding leaked raw secret value: %+v", f)
				}
			}
			if !foundRule {
				t.Errorf("findings = %+v, want rule %q", findings, tc.wantRule)
			}
			if strings.Contains(err.Error(), tc.secret) {
				t.Errorf("error message leaked raw secret value: %q", err.Error())
			}
		})
	}
}

func TestScanRequestForSecretsAllowsBenignRequests(t *testing.T) {
	req := Request{
		Model: "gpt-5-mini",
		Messages: []Message{
			{
				Role:    RoleSystem,
				Content: "You are a TypeScript developer. Read files and run unit tests locally.",
			},
			{
				Role:    RoleUser,
				Content: "Refactor `const key = process.env.OPENAI_API_KEY` and explain Bearer auth concepts without credentials. Also rename `sk-layout` CSS class.",
			},
		},
		Tools: []ToolDefinition{
			{
				Name:        "read_file",
				Description: "Read a workspace file by relative path",
				Parameters: map[string]ToolParamSchema{
					"path": {Type: ParamTypeString, Required: true},
				},
			},
		},
		Metadata: map[string]string{
			"task_id": "SH0-03",
		},
	}

	findings, err := ScanRequestForSecrets(req)
	if err != nil {
		t.Fatalf("ScanRequestForSecrets() unexpected error on clean request: %v (findings=%+v)", err, findings)
	}
	if len(findings) != 0 {
		t.Fatalf("ScanRequestForSecrets() findings = %+v, want empty", findings)
	}
}

func TestValidateToolCalls(t *testing.T) {
	allowlist := []ToolDefinition{
		{
			Name:        "read_file",
			Description: "Read file lines",
			Parameters: map[string]ToolParamSchema{
				"path":       {Type: ParamTypeString, Required: true},
				"max_lines":  {Type: ParamTypeInteger, Required: false},
				"show_empty": {Type: ParamTypeBoolean, Required: false},
				"tags": {
					Type:     ParamTypeArray,
					Required: false,
					Items:    &ToolParamSchema{Type: ParamTypeString},
				},
				"mode": {
					Type:     ParamTypeString,
					Required: false,
					Enum:     []string{"raw", "numbered"},
				},
			},
		},
		{
			Name:        "list_files",
			Description: "List workspace files",
			Parameters:  map[string]ToolParamSchema{},
		},
	}

	tests := []struct {
		name      string
		calls     []ToolCall
		allowlist []ToolDefinition
		wantErr   error
	}{
		{
			name:      "no tool calls is valid",
			calls:     nil,
			allowlist: allowlist,
			wantErr:   nil,
		},
		{
			name: "valid tool call with all parameter types",
			calls: []ToolCall{
				{
					ID:        "call-1",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"src/index.ts","max_lines":120,"show_empty":true,"tags":["ts","bench"],"mode":"numbered"}`),
				},
			},
			allowlist: allowlist,
			wantErr:   nil,
		},
		{
			name: "valid tool call with empty parameters object",
			calls: []ToolCall{
				{
					ID:        "call-2",
					Name:      "list_files",
					Arguments: json.RawMessage(`{}`),
				},
			},
			allowlist: allowlist,
			wantErr:   nil,
		},
		{
			name: "unlisted tool rejected",
			calls: []ToolCall{
				{
					ID:        "call-3",
					Name:      "exec_shell",
					Arguments: json.RawMessage(`{"cmd":"rm -rf /"}`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "tool call rejected when allowlist is empty",
			calls: []ToolCall{
				{
					ID:        "call-4",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"README.md"}`),
				},
			},
			allowlist: nil,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "missing tool call ID rejected",
			calls: []ToolCall{
				{
					ID:        "",
					Name:      "list_files",
					Arguments: json.RawMessage(`{}`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "malformed JSON rejected",
			calls: []ToolCall{
				{
					ID:        "call-5",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"README.md"`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "trailing JSON garbage rejected",
			calls: []ToolCall{
				{
					ID:        "call-6",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"README.md"}{"extra":1}`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "non-object JSON arguments rejected",
			calls: []ToolCall{
				{
					ID:        "call-7",
					Name:      "read_file",
					Arguments: json.RawMessage(`["README.md"]`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "null JSON arguments rejected",
			calls: []ToolCall{
				{
					ID:        "call-8",
					Name:      "list_files",
					Arguments: json.RawMessage(`null`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "missing required field rejected",
			calls: []ToolCall{
				{
					ID:        "call-9",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"max_lines":10}`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "unknown field rejected",
			calls: []ToolCall{
				{
					ID:        "call-10",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"a.ts","sudo":true}`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "wrong type for string rejected",
			calls: []ToolCall{
				{
					ID:        "call-11",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":123}`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "float rejected for integer field",
			calls: []ToolCall{
				{
					ID:        "call-12",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"a.ts","max_lines":12.5}`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "string rejected for integer field",
			calls: []ToolCall{
				{
					ID:        "call-13",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"a.ts","max_lines":"12"}`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "string rejected for boolean field",
			calls: []ToolCall{
				{
					ID:        "call-14",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"a.ts","show_empty":"true"}`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "non-array rejected for array field",
			calls: []ToolCall{
				{
					ID:        "call-15",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"a.ts","tags":"ts"}`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "wrong element type inside array rejected",
			calls: []ToolCall{
				{
					ID:        "call-16",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"a.ts","tags":["ts",42]}`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
		{
			name: "invalid enum value rejected",
			calls: []ToolCall{
				{
					ID:        "call-17",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"a.ts","mode":"hex"}`),
				},
			},
			allowlist: allowlist,
			wantErr:   ErrInvalidToolCall,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateToolCalls(tc.calls, tc.allowlist)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("ValidateToolCalls() unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateToolCalls() error = %v, want errors.Is(_, %v)", err, tc.wantErr)
			}
		})
	}
}
