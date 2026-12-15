package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// SecretFinding identifies a matched egress secret rule and its field location.
// It intentionally never stores or surfaces the matched secret material.
type SecretFinding struct {
	Rule     string
	Location string
}

type secretPattern struct {
	rule string
	re   *regexp.Regexp
}

var egressSecretPatterns = []secretPattern{
	{
		rule: "openai_api_key",
		re:   regexp.MustCompile(`\bsk-(?:proj-|svcacct-|live-|test-|ant-)?[A-Za-z0-9_-]{16,}\b`),
	},
	{
		rule: "github_pat",
		re:   regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	},
	{
		rule: "github_token",
		re:   regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
	},
	{
		rule: "aws_access_key_id",
		re:   regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	},
	{
		rule: "aws_secret_access_key",
		re:   regexp.MustCompile(`(?i)\bAWS_SECRET_ACCESS_KEY\s*[:=]\s*["']?[^\s"']{12,}["']?`),
	},
	{
		rule: "pem_private_key",
		re:   regexp.MustCompile(`-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`),
	},
	{
		rule: "bearer_token",
		re:   regexp.MustCompile(`(?i)\bBearer[ \t]+[A-Za-z0-9._~+/-]{16,}=*`),
	},
	{
		rule: "dotenv_secret",
		re:   regexp.MustCompile(`(?im)^[ \t]*(?:export[ \t]+)?[A-Z][A-Z0-9_]*(?:API_KEY|SECRET_KEY|ACCESS_KEY|PRIVATE_KEY|SECRET|TOKEN|PASSWORD|PASSWD|CREDENTIAL)[A-Z0-9_]*[ \t]*=[ \t]*["']?[^\s"'#]{8,}["']?`),
	},
}

// ScanRequestForSecrets inspects every outbound field of req for API keys, tokens,
// private keys, and .env secret assignments before the request can leave the host.
// Error messages never include the raw secret value.
func ScanRequestForSecrets(req Request) ([]SecretFinding, error) {
	var findings []SecretFinding
	scan := func(location, text string) {
		if text == "" {
			return
		}
		for _, p := range egressSecretPatterns {
			if p.re.MatchString(text) {
				findings = append(findings, SecretFinding{
					Rule:     p.rule,
					Location: location,
				})
			}
		}
	}

	scan("model", req.Model)

	for i, msg := range req.Messages {
		prefix := fmt.Sprintf("messages[%d]", i)
		scan(prefix+".content", msg.Content)
		scan(prefix+".name", msg.Name)
		scan(prefix+".tool_call_id", msg.ToolCallID)
		for j, tc := range msg.ToolCalls {
			tcPrefix := fmt.Sprintf("%s.tool_calls[%d]", prefix, j)
			scan(tcPrefix+".name", tc.Name)
			scan(tcPrefix+".arguments", string(tc.Arguments))
		}
	}

	for i, tool := range req.Tools {
		prefix := fmt.Sprintf("tools[%d]", i)
		scan(prefix+".name", tool.Name)
		scan(prefix+".description", tool.Description)
		paramNames := make([]string, 0, len(tool.Parameters))
		for k := range tool.Parameters {
			paramNames = append(paramNames, k)
		}
		sort.Strings(paramNames)
		for _, paramName := range paramNames {
			p := tool.Parameters[paramName]
			pPrefix := fmt.Sprintf("%s.parameters[%s]", prefix, paramName)
			scan(pPrefix+".name", paramName)
			scan(pPrefix+".description", p.Description)
			for idx, enumVal := range p.Enum {
				scan(fmt.Sprintf("%s.enum[%d]", pPrefix, idx), enumVal)
			}
		}
	}

	if len(req.Metadata) > 0 {
		keys := make([]string, 0, len(req.Metadata))
		for k := range req.Metadata {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			scan(fmt.Sprintf("metadata[%s].key", k), k)
			scan(fmt.Sprintf("metadata[%s]", k), req.Metadata[k])
		}
	}

	if len(findings) == 0 {
		return nil, nil
	}

	parts := make([]string, 0, len(findings))
	for _, f := range findings {
		parts = append(parts, fmt.Sprintf("%s@%s", f.Rule, f.Location))
	}
	return findings, fmt.Errorf("%w: blocked %d finding(s) [%s]", ErrSecretDetected, len(findings), strings.Join(parts, ", "))
}

// ValidateToolCalls enforces that every tool call proposed by a model targets an
// allowlisted ToolDefinition, carries strict JSON object arguments, satisfies all
// required fields, rejects unknown fields, and matches declared parameter types.
func ValidateToolCalls(calls []ToolCall, allowlist []ToolDefinition) error {
	if len(calls) == 0 {
		return nil
	}

	allowed := make(map[string]ToolDefinition, len(allowlist))
	for _, def := range allowlist {
		allowed[def.Name] = def
	}

	for i, call := range calls {
		if strings.TrimSpace(call.ID) == "" {
			return fmt.Errorf("%w: tool_calls[%d] missing id", ErrInvalidToolCall, i)
		}
		def, ok := allowed[call.Name]
		if !ok {
			return fmt.Errorf("%w: tool %q is not allowlisted", ErrInvalidToolCall, call.Name)
		}

		args, err := decodeStrictJSONObject(call.Arguments)
		if err != nil {
			return fmt.Errorf("%w: tool %q (id=%s): %v", ErrInvalidToolCall, call.Name, call.ID, err)
		}

		// Reject unknown fields before checking individual parameter types.
		for field := range args {
			if _, declared := def.Parameters[field]; !declared {
				return fmt.Errorf("%w: tool %q received unknown field %q", ErrInvalidToolCall, call.Name, field)
			}
		}

		// Validate required fields and type constraints in deterministic order.
		paramNames := make([]string, 0, len(def.Parameters))
		for name := range def.Parameters {
			paramNames = append(paramNames, name)
		}
		sort.Strings(paramNames)

		for _, name := range paramNames {
			schema := def.Parameters[name]
			val, present := args[name]
			if !present {
				if schema.Required {
					return fmt.Errorf("%w: tool %q missing required field %q", ErrInvalidToolCall, call.Name, name)
				}
				continue
			}
			if err := validateParamValue(name, val, schema); err != nil {
				return fmt.Errorf("%w: tool %q: %v", ErrInvalidToolCall, call.Name, err)
			}
		}
	}

	return nil
}

func decodeStrictJSONObject(raw json.RawMessage) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty arguments JSON")
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("arguments must be a JSON object")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("invalid JSON: %v", err)
	}
	if obj == nil {
		return nil, fmt.Errorf("arguments must be a non-null JSON object")
	}

	// Ensure there is no trailing data after the top-level JSON object.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing JSON data")
	}

	return obj, nil
}

func validateParamValue(field string, val any, schema ToolParamSchema) error {
	if val == nil {
		return fmt.Errorf("field %q must not be null", field)
	}

	switch schema.Type {
	case ParamTypeString:
		s, ok := val.(string)
		if !ok {
			return fmt.Errorf("field %q must be string", field)
		}
		if len(schema.Enum) > 0 && !slices.Contains(schema.Enum, s) {
			return fmt.Errorf("field %q value %q is not in allowed enum", field, s)
		}
		return nil

	case ParamTypeInteger:
		num, ok := val.(json.Number)
		if !ok {
			return fmt.Errorf("field %q must be integer", field)
		}
		if _, err := strconv.ParseInt(num.String(), 10, 64); err != nil {
			return fmt.Errorf("field %q must be integer (got %q)", field, num.String())
		}
		return nil

	case ParamTypeBoolean:
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("field %q must be boolean", field)
		}
		return nil

	case ParamTypeArray:
		items, ok := val.([]any)
		if !ok {
			return fmt.Errorf("field %q must be array", field)
		}
		if schema.Items != nil {
			for idx, elem := range items {
				elemField := fmt.Sprintf("%s[%d]", field, idx)
				if err := validateParamValue(elemField, elem, *schema.Items); err != nil {
					return err
				}
			}
		}
		return nil

	default:
		return fmt.Errorf("field %q has unsupported schema type %q", field, schema.Type)
	}
}
