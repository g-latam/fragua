package model

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"
)

func TestMockProviderScriptedSequenceAndRecording(t *testing.T) {
	mock := NewMockProvider("mock-openai",
		MockStep{
			Response: Response{
				ID:           "r1",
				Model:        "gpt-5-mini",
				Content:      "Checking file",
				FinishReason: FinishToolCalls,
				ToolCalls: []ToolCall{
					{
						ID:        "tc-1",
						Name:      "read_file",
						Arguments: json.RawMessage(`{"path":"main.go"}`),
					},
				},
				Usage: Usage{InputTokens: 100, OutputTokens: 25},
			},
		},
		MockStep{
			Err: ErrRateLimited,
		},
		MockStep{
			Response: Response{
				ID:           "r3",
				Model:        "gpt-5-mini",
				Content:      "Done",
				FinishReason: FinishStop,
				Usage:        Usage{InputTokens: 150, OutputTokens: 40},
			},
		},
	)

	if mock.Name() != "mock-openai" {
		t.Fatalf("Name() = %q, want %q", mock.Name(), "mock-openai")
	}

	req1 := Request{Model: "gpt-5-mini", Messages: []Message{{Role: RoleUser, Content: "step 1"}}}
	resp1, err := mock.Complete(context.Background(), req1)
	if err != nil {
		t.Fatalf("step 1 error: %v", err)
	}
	if resp1.Provider != "mock-openai" || len(resp1.ToolCalls) != 1 {
		t.Fatalf("step 1 unexpected response: %+v", resp1)
	}

	req2 := Request{Model: "gpt-5-mini", Messages: []Message{{Role: RoleUser, Content: "step 2"}}}
	if _, err := mock.Complete(context.Background(), req2); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("step 2 error = %v, want ErrRateLimited", err)
	}

	req3 := Request{Model: "gpt-5-mini", Messages: []Message{{Role: RoleUser, Content: "step 3"}}}
	resp3, err := mock.Complete(context.Background(), req3)
	if err != nil {
		t.Fatalf("step 3 error: %v", err)
	}
	if resp3.Content != "Done" {
		t.Fatalf("step 3 Content = %q, want %q", resp3.Content, "Done")
	}

	// Exhausted script returns ErrProviderUnavailable.
	if _, err := mock.Complete(context.Background(), req3); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("step 4 error = %v, want ErrProviderUnavailable", err)
	}

	if mock.CallCount() != 4 {
		t.Errorf("CallCount() = %d, want 4", mock.CallCount())
	}
	if calls := mock.Calls(); len(calls) != 4 || calls[0].Messages[0].Content != "step 1" {
		t.Errorf("Calls() did not preserve recorded requests: %+v", calls)
	}

	mock.Reset()
	if mock.CallCount() != 0 {
		t.Errorf("CallCount() after Reset() = %d, want 0", mock.CallCount())
	}
}

func TestGuardedClientEndToEndGuardsAndAccounting(t *testing.T) {
	pricing := PricingTable{
		"gpt-5-mini": {InputPerMillionUSD: 1.00, OutputPerMillionUSD: 2.00},
	}
	readFileTool := ToolDefinition{
		Name:        "read_file",
		Description: "Read a file in workspace",
		Parameters: map[string]ToolParamSchema{
			"path": {Type: ParamTypeString, Required: true},
		},
	}

	t.Run("blocks secret before calling provider", func(t *testing.T) {
		ledger, err := NewLedger(DefaultBudgetPolicy(), pricing)
		if err != nil {
			t.Fatalf("NewLedger() error: %v", err)
		}
		mock := NewMockProvider("mock", MockStep{
			Response: Response{ID: "should-not-run", Model: "gpt-5-mini", Content: "ok"},
		})
		client, err := NewGuardedClient(mock, ledger)
		if err != nil {
			t.Fatalf("NewGuardedClient() error: %v", err)
		}

		fakeKey := "sk-" + "live-0123456789abcdefghij"
		_, err = client.Complete(context.Background(), Request{
			Model:    "gpt-5-mini",
			Messages: []Message{{Role: RoleUser, Content: "Use " + fakeKey}},
		})
		if !errors.Is(err, ErrSecretDetected) {
			t.Fatalf("Complete() error = %v, want ErrSecretDetected", err)
		}
		if mock.CallCount() != 0 {
			t.Fatalf("provider was called %d times despite secret detection, want 0", mock.CallCount())
		}
		snap := ledger.Snapshot()
		if snap.TotalCalls != 1 || snap.FailedCalls != 1 || snap.TotalCostUSD != 0 {
			t.Errorf("unexpected ledger snapshot after secret block: %+v", snap)
		}
	})

	t.Run("rejects malformed or unauthorized tool calls while accounting provider cost", func(t *testing.T) {
		ledger, err := NewLedger(DefaultBudgetPolicy(), pricing)
		if err != nil {
			t.Fatalf("NewLedger() error: %v", err)
		}
		mock := NewMockProvider("mock",
			MockStep{
				Response: Response{
					ID:           "bad-tool-1",
					Model:        "gpt-5-mini",
					FinishReason: FinishToolCalls,
					ToolCalls: []ToolCall{
						{
							ID:        "tc-1",
							Name:      "delete_repo", // not allowlisted
							Arguments: json.RawMessage(`{}`),
						},
					},
					Usage: Usage{InputTokens: 1_000_000, OutputTokens: 500_000}, // $1 + $1 = $2
				},
			},
			MockStep{
				Response: Response{
					ID:           "bad-tool-2",
					Model:        "gpt-5-mini",
					FinishReason: FinishToolCalls,
					ToolCalls: []ToolCall{
						{
							ID:        "tc-2",
							Name:      "read_file",
							Arguments: json.RawMessage(`{"path": 999}`), // wrong type
						},
					},
					Usage: Usage{InputTokens: 500_000, OutputTokens: 0}, // $0.50
				},
			},
		)
		client, err := NewGuardedClient(mock, ledger)
		if err != nil {
			t.Fatalf("NewGuardedClient() error: %v", err)
		}

		req := Request{
			Model:    "gpt-5-mini",
			Messages: []Message{{Role: RoleUser, Content: "Read README.md"}},
			Tools:    []ToolDefinition{readFileTool},
		}

		if _, err := client.Complete(context.Background(), req); !errors.Is(err, ErrInvalidToolCall) {
			t.Fatalf("call 1 error = %v, want ErrInvalidToolCall", err)
		}
		if _, err := client.Complete(context.Background(), req); !errors.Is(err, ErrInvalidToolCall) {
			t.Fatalf("call 2 error = %v, want ErrInvalidToolCall", err)
		}

		snap := ledger.Snapshot()
		if snap.TotalCalls != 2 || snap.FailedCalls != 2 {
			t.Errorf("counts = (total=%d, fail=%d), want (2, 2)", snap.TotalCalls, snap.FailedCalls)
		}
		if math.Abs(float64(snap.TotalCostUSD)-2.50) > 1e-9 {
			t.Errorf("TotalCostUSD = %v, want 2.50 (provider tokens must still be billed)", snap.TotalCostUSD)
		}
	})

	t.Run("enforces budget cap before provider call and records provider errors", func(t *testing.T) {
		policy := BudgetPolicy{SoftWarningUSD: 0.50, HardCapUSD: 1.00, CeilingUSD: 350}
		ledger, err := NewLedger(policy, pricing)
		if err != nil {
			t.Fatalf("NewLedger() error: %v", err)
		}
		mock := NewMockProvider("mock",
			MockStep{
				Response: Response{
					ID:           "ok-1",
					Model:        "gpt-5-mini",
					Content:      "Calling read_file",
					FinishReason: FinishToolCalls,
					ToolCalls: []ToolCall{
						{
							ID:        "tc-1",
							Name:      "read_file",
							Arguments: json.RawMessage(`{"path":"go.mod"}`),
						},
					},
					Usage: Usage{InputTokens: 600_000, OutputTokens: 100_000}, // $0.60 + $0.20 = $0.80
				},
			},
			MockStep{Err: ErrTimeout},
			MockStep{
				Response: Response{
					ID:      "should-not-run",
					Model:   "gpt-5-mini",
					Content: "over budget",
				},
			},
		)
		client, err := NewGuardedClient(mock, ledger)
		if err != nil {
			t.Fatalf("NewGuardedClient() error: %v", err)
		}

		req := Request{
			Model:    "gpt-5-mini",
			Messages: []Message{{Role: RoleUser, Content: "Inspect go.mod"}},
			Tools:    []ToolDefinition{readFileTool},
		}

		// Call 1 succeeds: $0.80 spent -> crosses $0.50 soft warning.
		resp, err := client.Complete(context.Background(), req)
		if err != nil {
			t.Fatalf("call 1 unexpected error: %v", err)
		}
		if math.Abs(float64(resp.Cost)-0.80) > 1e-9 {
			t.Errorf("resp.Cost = %v, want 0.80", resp.Cost)
		}
		if !ledger.SoftWarningReached() {
			t.Errorf("SoftWarningReached() = false, want true")
		}

		// Call 2 times out at provider -> recorded as failed attempt.
		if _, err := client.Complete(context.Background(), req); !errors.Is(err, ErrTimeout) {
			t.Fatalf("call 2 error = %v, want ErrTimeout", err)
		}

		// Call 3 requests MaxOutputTokens=200_000 ($0.40 estimated) when only $0.20 remains -> refused BEFORE provider!
		reqOverCap := req
		reqOverCap.MaxOutputTokens = 200_000
		if _, err := client.Complete(context.Background(), reqOverCap); !errors.Is(err, ErrBudgetExceeded) {
			t.Fatalf("call 3 error = %v, want ErrBudgetExceeded", err)
		}
		if mock.CallCount() != 2 {
			t.Fatalf("mock.CallCount() = %d, want 2 (budget check must block before provider)", mock.CallCount())
		}

		snap := ledger.Snapshot()
		if snap.TotalCalls != 3 || snap.SuccessfulCalls != 1 || snap.FailedCalls != 2 {
			t.Errorf("unexpected ledger counts: %+v", snap)
		}
	})
}

func TestNewGuardedClientRejectsNilDependencies(t *testing.T) {
	pricing := PricingTable{"gpt-5-mini": {InputPerMillionUSD: 1, OutputPerMillionUSD: 1}}
	ledger, _ := NewLedger(DefaultBudgetPolicy(), pricing)
	mock := NewMockProvider("mock")

	if _, err := NewGuardedClient(nil, ledger); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("NewGuardedClient(nil, ledger) error = %v, want ErrInvalidRequest", err)
	}
	if _, err := NewGuardedClient(mock, nil); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("NewGuardedClient(mock, nil) error = %v, want ErrInvalidRequest", err)
	}
}
