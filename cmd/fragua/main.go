package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/g-latam/fragua/internal/api"
	"github.com/g-latam/fragua/internal/benchmark"
	"github.com/g-latam/fragua/internal/control"
	"github.com/g-latam/fragua/internal/model"
	"github.com/g-latam/fragua/internal/publisher"
	"github.com/g-latam/fragua/internal/recovery"
	"github.com/g-latam/fragua/internal/sandbox"
	"github.com/g-latam/fragua/internal/state"
)

const version = "0.1.0-phase0"

type cliApp struct {
	getenv           func(string) string
	now              func() time.Time
	serveFn          func(addr string, handler http.Handler) error
	httpClient       *http.Client
	modelProvider    model.Provider
	sandboxRunner    sandbox.Runner
	sandboxExecutor  sandbox.CommandExecutor
	gitPusher        publisher.GitPusher
	gitCommandRunner publisher.GitCommandRunner
	githubClient     publisher.GitHubClient
	processInspector  recovery.ProcessInspector
	processTree       control.ProcessTreeController
	benchmarkVerifier benchmark.Verifier
}

func newCLIApp() *cliApp {
	return &cliApp{
		getenv:  os.Getenv,
		now:     func() time.Time { return time.Now().UTC() },
		serveFn: defaultServe,
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	return newCLIApp().run(args, stdout, stderr)
}

func (app *cliApp) run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "version":
		fmt.Fprintf(stdout, "fragua %s\n", version)
		return 0
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	case "doctor":
		return app.runDoctor(args[1:], stdout, stderr)
	case "task":
		return app.runTask(args[1:], stdout, stderr)
	case "plan":
		return app.runPlan(args[1:], stdout, stderr)
	case "approve":
		return app.runApprove(args[1:], stdout, stderr)
	case "reconcile":
		return app.runReconcile(args[1:], stdout, stderr)
	case "stop":
		return app.runStop(args[1:], stdout, stderr)
	case "report":
		return app.runReport(args[1:], stdout, stderr)
	case "serve":
		return app.runServe(args[1:], stdout, stderr)
	case "model":
		return app.runModel(args[1:], stdout, stderr)
	case "run":
		return app.runWorker(args[1:], stdout, stderr)
	case "diff":
		return app.runDiff(args[1:], stdout, stderr)
	case "publish":
		return app.runPublish(args[1:], stdout, stderr)
	case "benchmark":
		return app.runBenchmark(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "fragua: unknown command %q\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: fragua <command> [flags]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  version     Print Fragua CLI version")
	fmt.Fprintln(w, "  help        Show this help message")
	fmt.Fprintln(w, "  doctor      Validate Lima sandbox manifest and factoryctl prerequisites")
	fmt.Fprintln(w, "  task        Manage durable local tasks (create, list, show)")
	fmt.Fprintln(w, "  plan        Record immutable plan revisions (record)")
	fmt.Fprintln(w, "  approve     Record human-only approvals (plan, publish)")
	fmt.Fprintln(w, "  model       Verify model provider contract and smoke tests (smoke)")
	fmt.Fprintln(w, "  run         Execute a bounded approved task inside a sandbox")
	fmt.Fprintln(w, "  diff        Package deterministic secret-scanned workspace diff")
	fmt.Fprintln(w, "  publish     Push approved feature branch, open PR, and collect CI evidence")
	fmt.Fprintln(w, "  reconcile   Run fail-closed crash/suspension recovery for a project")
	fmt.Fprintln(w, "  stop        Trigger local kill-switch for a task (never reverts remote state)")
	fmt.Fprintln(w, "  report      Render SMA-158 telemetry evaluation report from a JSON ledger")
	fmt.Fprintln(w, "  benchmark   Run the 10-task SH0-04 benchmark suite and render SMA-158 report")
	fmt.Fprintln(w, "  serve       Run local loopback-only authenticated HTTP API server")
}

func newHardenedHTTPServer(addr string, handler http.Handler) (*http.Server, error) {
	if err := api.ValidateLoopbackAddr(addr); err != nil {
		return nil, err
	}
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Minute,
		IdleTimeout:       60 * time.Second,
	}, nil
}

func defaultServe(addr string, handler http.Handler) error {
	srv, err := newHardenedHTTPServer(addr, handler)
	if err != nil {
		return err
	}
	return srv.ListenAndServe()
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func parseFlags(fs *flag.FlagSet, args []string, stderr io.Writer) (int, bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		return 2, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "%s: unexpected positional arguments: %s\n", fs.Name(), strings.Join(fs.Args(), " "))
		return 2, false
	}
	return 0, true
}

func writeJSONOutput(w io.Writer, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = w.Write(data)
	return err
}

func (app *cliApp) openStore(stateDir string) (*state.FileStore, error) {
	return state.NewFileStore(stateDir, state.WithClock(app.now))
}

func listProjectIDs(stateDir string) ([]state.ProjectID, error) {
	absRoot, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, fmt.Errorf("resolve state dir: %w", err)
	}
	projectsDir := filepath.Join(absRoot, "projects")
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []state.ProjectID{}, nil
		}
		return nil, fmt.Errorf("read projects dir: %w", err)
	}

	var projects []state.ProjectID
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid := state.ProjectID(entry.Name())
		if err := pid.Validate(); err != nil {
			continue
		}
		projects = append(projects, pid)
	}
	sort.Slice(projects, func(i, j int) bool {
		return projects[i] < projects[j]
	})
	return projects, nil
}

func generateApprovalID(prefix string) (state.ApprovalID, error) {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate approval id: %w", err)
	}
	return state.ApprovalID(prefix + "-" + hex.EncodeToString(buf[:])), nil
}
