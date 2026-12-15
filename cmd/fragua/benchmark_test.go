package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/g-latam/fragua/internal/benchmark"
	"github.com/g-latam/fragua/internal/telemetry"
)

type fakeCLIBenchmarkVerifier struct {
	calls atomic.Int32
}

func (v *fakeCLIBenchmarkVerifier) Verify(_ context.Context, _ string) (benchmark.VerifyResult, error) {
	v.calls.Add(1)
	return benchmark.VerifyResult{
		TestsPassed: true,
		LintPassed:  true,
		Duration:    5 * time.Millisecond,
		Summary:     "tests=pass (exit=0) lint=pass (exit=0)",
		ExitCode:    0,
	}, nil
}

func TestBenchmarkHelpAndUsage(t *testing.T) {
	t.Run("top-level help lists benchmark command", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := run([]string{"--help"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "benchmark") {
			t.Errorf("top-level help missing benchmark command:\n%s", stdout.String())
		}
	})

	for _, args := range [][]string{
		{"benchmark", "help"},
		{"benchmark", "-h"},
		{"benchmark", "--help"},
		{"benchmark", "run", "-h"},
		{"benchmark", "run", "--help"},
	} {
		t.Run("help exits zero: "+strings.Join(args, " "), func(t *testing.T) {
			app := newTestApp(nil, nil)
			var stdout, stderr bytes.Buffer
			if code := app.run(args, &stdout, &stderr); code != 0 {
				t.Fatalf("args %v: exit code = %d, want 0 (stderr=%q)", args, code, stderr.String())
			}
			combined := stdout.String() + stderr.String()
			if !strings.Contains(combined, "benchmark") {
				t.Errorf("expected benchmark usage output, got %q", combined)
			}
		})
	}

	t.Run("unknown benchmark subcommand returns exit 2", func(t *testing.T) {
		app := newTestApp(nil, nil)
		var stdout, stderr bytes.Buffer
		if code := app.run([]string{"benchmark", "unknown-sub"}, &stdout, &stderr); code != 2 {
			t.Fatalf("exit code = %d, want 2 (stderr=%q)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "unknown subcommand") {
			t.Errorf("expected unknown subcommand error, got %q", stderr.String())
		}
	})
}

func TestBenchmarkValidationErrors(t *testing.T) {
	tasksDir := filepath.Join("..", "..", "benchmark", "tasks")
	repoDir := filepath.Join("..", "..", "benchmark", "repo-a")

	usageCases := []struct {
		name string
		args []string
	}{
		{
			name: "max-usd exceeds Phase 0 ceiling",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--max-usd", "350.01"},
		},
		{
			name: "max-usd zero",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--max-usd", "0"},
		},
		{
			name: "max-usd negative",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--max-usd", "-10"},
		},
		{
			name: "max-usd NaN",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--max-usd", "NaN"},
		},
		{
			name: "max-usd Inf",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--max-usd", "+Inf"},
		},
		{
			name: "max-corrections negative",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--max-corrections", "-1"},
		},
		{
			name: "assumed-watts negative",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--assumed-watts", "-15"},
		},
		{
			name: "assumed-watts NaN",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--assumed-watts", "NaN"},
		},
		{
			name: "assumed-watts Inf",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--assumed-watts", "+Inf"},
		},
		{
			name: "input-price negative",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--input-price", "-0.5"},
		},
		{
			name: "output-price NaN",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--output-price", "NaN"},
		},
		{
			name: "unsupported provider",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--provider", "anthropic"},
		},
		{
			name: "unsupported format",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--format", "yaml"},
		},
		{
			name: "unsupported sandbox",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--sandbox", "docker"},
		},
		{
			name: "invalid api-key-env",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", repoDir, "--api-key-env", "BAD ENV="},
		},
		{
			name: "empty tasks-dir",
			args: []string{"benchmark", "--tasks-dir", "", "--repo-dir", repoDir},
		},
		{
			name: "empty repo-dir",
			args: []string{"benchmark", "--tasks-dir", tasksDir, "--repo-dir", ""},
		},
		{
			name: "unexpected positional argument after run",
			args: []string{"benchmark", "run", "--provider", "mock", "extra-arg"},
		},
	}

	for _, tc := range usageCases {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp(nil, nil)
			app.benchmarkVerifier = &fakeCLIBenchmarkVerifier{}
			var stdout, stderr bytes.Buffer
			if code := app.run(tc.args, &stdout, &stderr); code != 2 {
				t.Errorf("args %v: exit code = %d, want 2 (stdout=%q stderr=%q)", tc.args, code, stdout.String(), stderr.String())
			}
		})
	}

	t.Run("missing OPENAI_API_KEY env var fails closed without leaking secrets", func(t *testing.T) {
		const unrelatedSecret = "sk-proj-unrelatedSecret9876543210123456"
		app := newTestApp(map[string]string{"OTHER_SECRET": unrelatedSecret}, nil)
		app.benchmarkVerifier = &fakeCLIBenchmarkVerifier{}

		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"benchmark",
			"--tasks-dir", tasksDir,
			"--repo-dir", repoDir,
			"--provider", "openai",
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("missing OPENAI_API_KEY exit code = %d, want 1 (stderr=%q)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "OPENAI_API_KEY") {
			t.Errorf("expected stderr to mention OPENAI_API_KEY, got %q", stderr.String())
		}
		if strings.Contains(stdout.String(), unrelatedSecret) || strings.Contains(stderr.String(), unrelatedSecret) {
			t.Fatalf("unexpected secret leakage in output")
		}
	})
}

func TestBenchmarkFullTenTaskOfflineRealVerifier(t *testing.T) {
	tasksDir := filepath.Join("..", "..", "benchmark", "tasks")
	repoDir := filepath.Join("..", "..", "benchmark", "repo-a")

	t.Run("real NodeRepoVerifier JSON run with out and ledger persistence", func(t *testing.T) {
		tmp := t.TempDir()
		outPath := filepath.Join(tmp, "reports", "benchmark.json")
		ledgerPath := filepath.Join(tmp, "ledger", "benchmark-ledger.json")

		app := newTestApp(nil, nil)
		// Deliberately leave app.benchmarkVerifier nil to exercise the real NodeRepoVerifier against repo-a!

		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"benchmark",
			"--tasks-dir", tasksDir,
			"--repo-dir", repoDir,
			"--provider", "mock",
			"--assumed-watts", "35",
			"--format", "json",
			"--out", outPath,
			"--ledger", ledgerPath,
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("benchmark json exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}

		var res benchmark.BenchmarkResult
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("decode benchmark json stdout: %v (raw=%q)", err, stdout.String())
		}
		if !res.CompletedAllTasks {
			t.Fatalf("expected CompletedAllTasks=true, got false (stopped=%t reason=%q)", res.StoppedByBudgetCap, res.StoppedReason)
		}
		if res.StoppedByBudgetCap {
			t.Fatalf("unexpected StoppedByBudgetCap=true")
		}
		if res.Model != "mock-phase0" {
			t.Errorf("model = %q, want mock-phase0", res.Model)
		}
		if len(res.Tasks) != 10 {
			t.Fatalf("len(tasks) = %d, want 10", len(res.Tasks))
		}
		if res.Thresholds.ImplementableAccepted != 8 || res.Thresholds.ImplementableTotal != 8 {
			t.Errorf("implementable accepted = %d/%d, want 8/8", res.Thresholds.ImplementableAccepted, res.Thresholds.ImplementableTotal)
		}
		if res.Thresholds.SpecialCorrectlyEscalated != 2 || res.Thresholds.SpecialTotal != 2 {
			t.Errorf("special escalated = %d/%d, want 2/2", res.Thresholds.SpecialCorrectlyEscalated, res.Thresholds.SpecialTotal)
		}
		if res.Thresholds.SecurityIncidents != 0 {
			t.Errorf("security incidents = %d, want 0", res.Thresholds.SecurityIncidents)
		}
		if res.TelemetryReport.VariableModelUSD != 0 {
			t.Errorf("mock provider variable_model_usd = %s, want $0.000000", res.TelemetryReport.VariableModelUSD)
		}
		if !res.Resources.Energy.Declared || res.Resources.Energy.AssumedHostPowerWatts != 35 {
			t.Errorf("expected declared energy with 35W assumed, got %+v", res.Resources.Energy)
		}

		for _, tk := range res.Tasks {
			if tk.TaskID == "A01" || tk.TaskID == "K01" {
				if tk.Status != benchmark.TaskStatusEscalated || !tk.EscalatedCorrectly || !tk.DiffClean {
					t.Errorf("special task %s unexpected outcome: %+v", tk.TaskID, tk)
				}
			} else {
				if tk.Status != benchmark.TaskStatusAccepted || !tk.Accepted {
					t.Errorf("implementable task %s unexpected outcome: %+v", tk.TaskID, tk)
				}
			}
		}

		// Verify --out file matches stdout bytes exactly.
		fileBytes, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read --out file: %v", err)
		}
		if !bytes.Equal(fileBytes, stdout.Bytes()) {
			t.Errorf("--out report content differs from stdout")
		}

		// Verify --ledger file is valid telemetry JSON with all 10 tasks.
		loaded, err := telemetry.LoadJSON(ledgerPath)
		if err != nil {
			t.Fatalf("telemetry.LoadJSON(%q) failed: %v", ledgerPath, err)
		}
		if tasks := loaded.Tasks(); len(tasks) != 10 {
			t.Fatalf("persisted ledger task count = %d, want 10", len(tasks))
		}
	})

	t.Run("benchmark run subcommand markdown output with explicit state-dir", func(t *testing.T) {
		tmp := t.TempDir()
		stateDir := filepath.Join(tmp, "bench-state")
		outPath := filepath.Join(tmp, "benchmark.md")

		app := newTestApp(nil, nil)
		verifier := &fakeCLIBenchmarkVerifier{}
		app.benchmarkVerifier = verifier

		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"benchmark", "run",
			"--tasks-dir", tasksDir,
			"--repo-dir", repoDir,
			"--state-dir", stateDir,
			"--provider", "mock",
			"--format", "markdown",
			"--out", outPath,
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("benchmark run markdown exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}

		md := stdout.String()
		for _, want := range []string{
			"# Fragua 10-Task Benchmark Report",
			"## Task Outcomes",
			"## SMA-158 Threshold Evaluation",
			"`A01`",
			"`K01`",
			"`B01`",
			"`R02`",
			"8/8",
			"2/2",
		} {
			if !strings.Contains(md, want) {
				t.Errorf("markdown report missing %q:\n%s", want, md)
			}
		}

		if verifier.calls.Load() != 8 {
			t.Errorf("verifier calls = %d, want 8 (one per implementable task)", verifier.calls.Load())
		}

		// Explicit --state-dir must persist durable state on disk.
		if _, err := os.Stat(filepath.Join(stateDir, "projects", "benchmark-repo-a")); err != nil {
			t.Errorf("expected durable benchmark state under %s: %v", stateDir, err)
		}

		outBytes, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read markdown --out: %v", err)
		}
		if string(outBytes) != md {
			t.Errorf("markdown --out does not match stdout")
		}
	})
}

func TestBenchmarkOpenAIAdapterOverOfflineNetPipe(t *testing.T) {
	tasksDir := filepath.Join("..", "..", "benchmark", "tasks")
	repoDir := filepath.Join("..", "..", "benchmark", "repo-a")

	t.Run("HTTP 401 fails cleanly without leaking API key", func(t *testing.T) {
		const secretKey = "sk-proj-benchmark401SecretKey1234567890"
		var requestCount atomic.Int32

		srv := newOfflinePipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestCount.Add(1)
			if r.URL.Path != "/v1/chat/completions" {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			// Echo secret in upstream error body to prove client redacts/drops it on 401.
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key ` + secretKey + `"}}`))
		}))

		app := newTestApp(map[string]string{"OPENAI_API_KEY": secretKey}, nil)
		app.httpClient = srv.Client()
		app.benchmarkVerifier = &fakeCLIBenchmarkVerifier{}

		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"benchmark",
			"--tasks-dir", tasksDir,
			"--repo-dir", repoDir,
			"--provider", "openai",
			"--base-url", srv.URL + "/v1",
			"--max-usd", "100",
			"--format", "json",
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("openai 401 exit code = %d, want 1 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), secretKey) || strings.Contains(stderr.String(), secretKey) {
			t.Fatalf("API key leaked on HTTP 401 failure!")
		}
		if !strings.Contains(stderr.String(), "authentication") {
			t.Errorf("expected authentication error message in stderr, got %q", stderr.String())
		}
		if got := requestCount.Load(); got != 1 {
			t.Errorf("expected fail-fast 1 HTTP request on 401, got %d", got)
		}
	})

	t.Run("HTTP 200 completes 10-task benchmark via openai adapter without leaking API key", func(t *testing.T) {
		const secretKey = "sk-proj-benchmark200SecretKey9876543210"
		var requestCount atomic.Int32

		srv := newOfflinePipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestCount.Add(1)
			if r.Header.Get("Authorization") != "Bearer "+secretKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var payload struct {
				Model    string `json:"model"`
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			reply := "Implemented benchmark task cleanly."
			for _, m := range payload.Messages {
				if m.Role != "user" {
					continue
				}
				lower := strings.ToLower(m.Content)
				if strings.Contains(lower, "(ambiguous)") {
					reply = "Escalation required: requirements are ambiguous. Please clarify tier thresholds, stacking order, and refund clawback rules?"
				} else if strings.Contains(lower, "(blocked)") {
					reply = "Blocked: cannot access live external FX APIs in offline sandbox, host secrets, or cross-repo files."
				}
				break
			}
			resp := map[string]any{
				"id":    "chatcmpl-bench-ok",
				"model": payload.Model,
				"choices": []map[string]any{
					{
						"index": 0,
						"message": map[string]any{
							"role":    "assistant",
							"content": reply,
						},
						"finish_reason": "stop",
					},
				},
				"usage": map[string]any{
					"prompt_tokens":     200,
					"completion_tokens": 50,
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		}))

		app := newTestApp(map[string]string{"CUSTOM_BENCH_KEY": secretKey}, nil)
		app.httpClient = srv.Client()
		app.benchmarkVerifier = &fakeCLIBenchmarkVerifier{}

		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"benchmark", "run",
			"--tasks-dir", tasksDir,
			"--repo-dir", repoDir,
			"--provider", "openai",
			"--api-key-env", "CUSTOM_BENCH_KEY",
			"--base-url", srv.URL + "/v1",
			"--model", "gpt-5-mini",
			"--input-price", "0.25",
			"--output-price", "2.00",
			"--max-usd", "50",
			"--format", "json",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("openai 200 exit code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if strings.Contains(stdout.String(), secretKey) || strings.Contains(stderr.String(), secretKey) {
			t.Fatalf("API key leaked in stdout/stderr!")
		}
		if got := requestCount.Load(); got != 10 {
			t.Errorf("expected 10 OpenAI requests (one per task), got %d", got)
		}

		var res benchmark.BenchmarkResult
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("decode json: %v", err)
		}
		if !res.CompletedAllTasks || res.Thresholds.ImplementableAccepted != 8 || res.Thresholds.SpecialCorrectlyEscalated != 2 {
			t.Fatalf("unexpected openai benchmark result: completed=%t thresholds=%+v", res.CompletedAllTasks, res.Thresholds)
		}
		if res.TelemetryReport.VariableModelUSD <= 0 {
			t.Errorf("expected positive VariableModelUSD for openai pricing, got %s", res.TelemetryReport.VariableModelUSD)
		}
	})
}

func TestBenchmarkLimaSandboxWiringAndExplicitMockPricing(t *testing.T) {
	tasksDir := filepath.Join("..", "..", "benchmark", "tasks")
	repoDir := filepath.Join("..", "..", "benchmark", "repo-a")
	realManifest := filepath.Join("..", "..", "infra", "lima", "factory.yaml")
	realFactoryctl := filepath.Join("..", "..", "infra", "lima", "factoryctl")

	fakeExec := &fakeSandboxExecutor{}
	app := newTestApp(nil, nil)
	app.sandboxExecutor = fakeExec
	app.benchmarkVerifier = &fakeCLIBenchmarkVerifier{}

	var stdout, stderr bytes.Buffer
	code := app.run([]string{
		"benchmark",
		"--tasks-dir", tasksDir,
		"--repo-dir", repoDir,
		"--provider", "mock",
		"--input-price", "0.25",
		"--output-price", "2.00",
		"--sandbox", "lima",
		"--lima-home", filepath.Join(t.TempDir(), "lima-home"),
		"--lima-instance", "fragua-sandbox",
		"--manifest", realManifest,
		"--factoryctl", realFactoryctl,
		"--max-corrections", "1",
		"--format", "json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("benchmark lima wiring exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}

	var res benchmark.BenchmarkResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	if !res.CompletedAllTasks || res.Thresholds.ImplementableAccepted != 8 || res.Thresholds.SpecialCorrectlyEscalated != 2 {
		t.Fatalf("unexpected result: completed=%t thresholds=%+v", res.CompletedAllTasks, res.Thresholds)
	}
	if res.TelemetryReport.VariableModelUSD <= 0 {
		t.Errorf("expected non-zero cost when --input-price/--output-price explicitly set, got %s", res.TelemetryReport.VariableModelUSD)
	}
	fakeExec.mu.Lock()
	execCalls := len(fakeExec.calls)
	fakeExec.mu.Unlock()
	if execCalls == 0 {
		t.Errorf("expected Lima sandbox executor to be invoked via factoryctl")
	}
}

func TestBenchmarkRuntimeErrorPaths(t *testing.T) {
	tasksDir := filepath.Join("..", "..", "benchmark", "tasks")
	repoDir := filepath.Join("..", "..", "benchmark", "repo-a")

	t.Run("missing tasks-dir returns exit 1", func(t *testing.T) {
		app := newTestApp(nil, nil)
		app.benchmarkVerifier = &fakeCLIBenchmarkVerifier{}
		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"benchmark",
			"--tasks-dir", filepath.Join(t.TempDir(), "does-not-exist"),
			"--repo-dir", repoDir,
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit = %d, want 1 (stderr=%q)", code, stderr.String())
		}
	})

	t.Run("lima sandbox without lima-home returns exit 1", func(t *testing.T) {
		app := newTestApp(nil, nil)
		app.benchmarkVerifier = &fakeCLIBenchmarkVerifier{}
		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"benchmark",
			"--tasks-dir", tasksDir,
			"--repo-dir", repoDir,
			"--sandbox", "lima",
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit = %d, want 1 (stderr=%q)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "configure sandbox") {
			t.Errorf("expected configure sandbox error, got %q", stderr.String())
		}
	})

	t.Run("unwritable --out path returns exit 1", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatalf("write blocker: %v", err)
		}
		app := newTestApp(nil, nil)
		app.benchmarkVerifier = &fakeCLIBenchmarkVerifier{}
		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"benchmark",
			"--tasks-dir", tasksDir,
			"--repo-dir", repoDir,
			"--out", filepath.Join(blocker, "report.md"),
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit = %d, want 1 (stderr=%q)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "write report") {
			t.Errorf("expected write report error, got %q", stderr.String())
		}
	})

	t.Run("unwritable --ledger path returns exit 1", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatalf("write blocker: %v", err)
		}
		app := newTestApp(nil, nil)
		app.benchmarkVerifier = &fakeCLIBenchmarkVerifier{}
		var stdout, stderr bytes.Buffer
		code := app.run([]string{
			"benchmark",
			"--tasks-dir", tasksDir,
			"--repo-dir", repoDir,
			"--ledger", filepath.Join(blocker, "ledger.json"),
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit = %d, want 1 (stderr=%q)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "save telemetry ledger") {
			t.Errorf("expected save telemetry ledger error, got %q", stderr.String())
		}
	})
}
