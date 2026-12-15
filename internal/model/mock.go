package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// MockStep defines one scripted response or error for MockProvider.
type MockStep struct {
	Response Response
	Err      error
	Handler  func(ctx context.Context, req Request) (Response, error)
}

// MockProvider is a deterministic, thread-safe Provider for offline TDD.
type MockProvider struct {
	mu    sync.Mutex
	name  string
	steps []MockStep
	index int
	calls []Request
}

// NewMockProvider creates a MockProvider with a deterministic sequence of scripted steps.
func NewMockProvider(name string, steps ...MockStep) *MockProvider {
	if name == "" {
		name = "mock"
	}
	stepsCopy := make([]MockStep, len(steps))
	copy(stepsCopy, steps)
	return &MockProvider{
		name:  name,
		steps: stepsCopy,
	}
}

// Name returns the mock provider identifier.
func (m *MockProvider) Name() string {
	return m.name
}

// Complete records the request and returns the next scripted response or error.
func (m *MockProvider) Complete(ctx context.Context, req Request) (Response, error) {
	m.mu.Lock()
	m.calls = append(m.calls, cloneRequest(req))
	if m.index >= len(m.steps) {
		m.mu.Unlock()
		return Response{}, fmt.Errorf("%w: mock provider %q has no remaining scripted steps", ErrProviderUnavailable, m.name)
	}
	step := m.steps[m.index]
	m.index++
	m.mu.Unlock()

	if step.Handler != nil {
		resp, err := step.Handler(ctx, req)
		if err == nil {
			if resp.Provider == "" {
				resp.Provider = m.name
			}
			if resp.Model == "" {
				resp.Model = req.Model
			}
		}
		return resp, err
	}

	if step.Err != nil {
		return step.Response, step.Err
	}

	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return Response{}, fmt.Errorf("%w: %v", ErrTimeout, err)
		}
		return Response{}, err
	}

	resp := step.Response
	if resp.Provider == "" {
		resp.Provider = m.name
	}
	if resp.Model == "" {
		resp.Model = req.Model
	}
	return resp, nil
}

// Calls returns a defensive copy of all requests received by the mock provider.
func (m *MockProvider) Calls() []Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Request, len(m.calls))
	for i, c := range m.calls {
		out[i] = cloneRequest(c)
	}
	return out
}

// CallCount returns the total number of Complete invocations received.
func (m *MockProvider) CallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

// Reset rewinds the script cursor and clears recorded calls.
func (m *MockProvider) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.index = 0
	m.calls = nil
}

func cloneRequest(req Request) Request {
	cp := req
	if req.Messages != nil {
		cp.Messages = make([]Message, len(req.Messages))
		for i, msg := range req.Messages {
			msgCopy := msg
			if msg.ToolCalls != nil {
				msgCopy.ToolCalls = make([]ToolCall, len(msg.ToolCalls))
				for j, tc := range msg.ToolCalls {
					var argsCopy json.RawMessage
					if tc.Arguments != nil {
						argsCopy = make(json.RawMessage, len(tc.Arguments))
						copy(argsCopy, tc.Arguments)
					}
					msgCopy.ToolCalls[j] = ToolCall{
						ID:        tc.ID,
						Name:      tc.Name,
						Arguments: argsCopy,
					}
				}
			}
			cp.Messages[i] = msgCopy
		}
	}
	if req.Tools != nil {
		cp.Tools = make([]ToolDefinition, len(req.Tools))
		copy(cp.Tools, req.Tools)
	}
	if req.Temperature != nil {
		t := *req.Temperature
		cp.Temperature = &t
	}
	if req.Metadata != nil {
		cp.Metadata = make(map[string]string, len(req.Metadata))
		for k, v := range req.Metadata {
			cp.Metadata[k] = v
		}
	}
	return cp
}

// GuardedClient composes request validation, egress secret scanning, budget cap checks,
// provider dispatch, usage/cost ledger recording, and strict tool-call validation.
type GuardedClient struct {
	provider Provider
	ledger   *Ledger
}

// NewGuardedClient builds a GuardedClient wrapping provider with ledger accounting.
func NewGuardedClient(provider Provider, ledger *Ledger) (*GuardedClient, error) {
	if provider == nil {
		return nil, fmt.Errorf("%w: provider must not be nil", ErrInvalidRequest)
	}
	if ledger == nil {
		return nil, fmt.Errorf("%w: ledger must not be nil", ErrInvalidRequest)
	}
	return &GuardedClient{
		provider: provider,
		ledger:   ledger,
	}, nil
}

// Name returns the underlying provider name.
func (c *GuardedClient) Name() string {
	return c.provider.Name()
}

// Ledger exposes the accounting ledger attached to the client.
func (c *GuardedClient) Ledger() *Ledger {
	return c.ledger
}

// Complete executes the full Fragua safety pipeline around Provider.Complete:
//  1. Validate request structure
//  2. Scan outbound payload for secrets (blocks before leaving host)
//  3. Enforce budget hard cap (blocks before exceeding authorized limit)
//  4. Dispatch to underlying Provider
//  5. Validate returned tool calls against allowlist & parameter schemas
//  6. Record every attempt (success or failure) with token/USD accounting
func (c *GuardedClient) Complete(ctx context.Context, req Request) (Response, error) {
	if err := req.Validate(); err != nil {
		_, _ = c.ledger.Record(c.provider.Name(), req.Model, Usage{}, err)
		return Response{}, err
	}

	if _, err := ScanRequestForSecrets(req); err != nil {
		_, _ = c.ledger.Record(c.provider.Name(), req.Model, Usage{}, err)
		return Response{}, err
	}

	estimatedCost := CostUSD(0)
	if est, ok := c.ledger.EstimateOutputCost(req.Model, req.MaxOutputTokens); ok {
		estimatedCost = est
	}
	if err := c.ledger.CheckBudget(estimatedCost); err != nil {
		_, _ = c.ledger.Record(c.provider.Name(), req.Model, Usage{}, err)
		return Response{}, err
	}

	resp, err := c.provider.Complete(ctx, req)
	effectiveModel := resp.Model
	if effectiveModel == "" {
		effectiveModel = req.Model
	}

	if err != nil {
		_, _ = c.ledger.Record(c.provider.Name(), effectiveModel, resp.Usage, err)
		return Response{}, err
	}

	toolErr := ValidateToolCalls(resp.ToolCalls, req.Tools)
	entry, pricingErr := c.ledger.Record(c.provider.Name(), effectiveModel, resp.Usage, toolErr)
	if toolErr != nil {
		return Response{}, toolErr
	}
	if pricingErr != nil {
		return Response{}, pricingErr
	}

	if resp.Provider == "" {
		resp.Provider = c.provider.Name()
	}
	resp.Model = effectiveModel
	resp.Cost = entry.CostUSD
	return resp, nil
}
