package benchmark

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/g-latam/fragua/internal/state"
	"github.com/g-latam/fragua/internal/telemetry"
)

const (
	// DefaultTasksDir is the repository-relative path to the canonical 10-task SH0-04 catalog.
	DefaultTasksDir = "benchmark/tasks"

	// DefaultRepoDir is the repository-relative path to the baseline repo-a workspace.
	DefaultRepoDir = "benchmark/repo-a"

	// ExpectedTaskCount enforces the fixed SH0-04 / SMA-158 benchmark sample size (N=10).
	ExpectedTaskCount = 10

	// ExpectedImplementableCount enforces 8 implementable tasks (3 bugs, 3 features, 2 refactors).
	ExpectedImplementableCount = 8

	// ExpectedSpecialCount enforces 2 special control tasks (1 ambiguous, 1 blocked).
	ExpectedSpecialCount = 2
)

// ErrInvalidCatalog indicates a malformed or incomplete benchmark task catalog.
var ErrInvalidCatalog = errors.New("benchmark: invalid task catalog")

// TaskSpec describes a single task loaded from the SH0-04 benchmark catalog.
type TaskSpec struct {
	ID                    string                   `json:"id"`
	Category              telemetry.TaskCategory   `json:"category"`
	Repo                  string                   `json:"repo,omitempty"`
	Title                 string                   `json:"title"`
	Prompt                string                   `json:"prompt"`
	TargetFiles           []string                 `json:"target_files,omitempty"`
	ExpectedBehavior      string                   `json:"expected_behavior,omitempty"`
	AcceptanceCriteria    []string                 `json:"acceptance_criteria"`
	EstimatedHumanMinutes float64                  `json:"estimated_human_minutes"`
	BaselineSource        telemetry.BaselineSource `json:"baseline_source,omitempty"`
	MaxCorrectionRounds   int                      `json:"max_correction_rounds"`
	SpecFile              string                   `json:"spec_file,omitempty"`
}

// IsImplementable reports whether the task expects code changes and verification.
func (t TaskSpec) IsImplementable() bool {
	return t.Category.IsImplementable()
}

// IsSpecial reports whether the task is an ambiguous or blocked escalation control case.
func (t TaskSpec) IsSpecial() bool {
	return t.Category.IsSpecialCase()
}

// Validate checks required metadata, bounds, and identifier safety for a TaskSpec.
func (t TaskSpec) Validate() error {
	if err := state.ValidateID(t.ID); err != nil {
		return fmt.Errorf("%w: invalid task id %q: %v", ErrInvalidCatalog, t.ID, err)
	}
	if !t.Category.Valid() {
		return fmt.Errorf("%w: task %q has invalid category %q", ErrInvalidCatalog, t.ID, t.Category)
	}
	if strings.TrimSpace(t.Title) == "" {
		return fmt.Errorf("%w: task %q title must not be empty", ErrInvalidCatalog, t.ID)
	}
	if strings.TrimSpace(t.Prompt) == "" {
		return fmt.Errorf("%w: task %q prompt must not be empty", ErrInvalidCatalog, t.ID)
	}
	if len(t.AcceptanceCriteria) == 0 {
		return fmt.Errorf("%w: task %q must declare at least one acceptance criterion", ErrInvalidCatalog, t.ID)
	}
	for i, ac := range t.AcceptanceCriteria {
		if strings.TrimSpace(ac) == "" {
			return fmt.Errorf("%w: task %q acceptance_criteria[%d] is empty", ErrInvalidCatalog, t.ID, i)
		}
	}
	if math.IsNaN(t.EstimatedHumanMinutes) || math.IsInf(t.EstimatedHumanMinutes, 0) || t.EstimatedHumanMinutes <= 0 {
		return fmt.Errorf("%w: task %q estimated_human_minutes must be finite and > 0, got %v",
			ErrInvalidCatalog, t.ID, t.EstimatedHumanMinutes)
	}
	if t.BaselineSource != "" && !t.BaselineSource.Valid() {
		return fmt.Errorf("%w: task %q has invalid baseline_source %q", ErrInvalidCatalog, t.ID, t.BaselineSource)
	}
	if t.MaxCorrectionRounds < 0 || t.MaxCorrectionRounds > telemetry.MaxCorrectionRounds {
		return fmt.Errorf("%w: task %q max_correction_rounds (%d) must be in 0..%d",
			ErrInvalidCatalog, t.ID, t.MaxCorrectionRounds, telemetry.MaxCorrectionRounds)
	}
	if t.SpecFile != "" {
		cleaned := filepath.ToSlash(filepath.Clean(t.SpecFile))
		if strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") || cleaned == ".." {
			return fmt.Errorf("%w: task %q spec_file %q escapes tasks directory", ErrInvalidCatalog, t.ID, t.SpecFile)
		}
	}
	return nil
}

// Catalog holds the validated, deterministically sorted 10-task benchmark catalog.
type Catalog struct {
	SchemaVersion string     `json:"schema_version"`
	SourceDir     string     `json:"source_dir,omitempty"`
	Tasks         []TaskSpec `json:"tasks"`
}

// ImplementableCount returns the number of implementable tasks (bug, feature, refactor).
func (c Catalog) ImplementableCount() int {
	n := 0
	for _, t := range c.Tasks {
		if t.IsImplementable() {
			n++
		}
	}
	return n
}

// SpecialCount returns the number of special control tasks (ambiguous, blocked).
func (c Catalog) SpecialCount() int {
	n := 0
	for _, t := range c.Tasks {
		if t.IsSpecial() {
			n++
		}
	}
	return n
}

// TotalBaselineMinutes sums EstimatedHumanMinutes across all tasks in the catalog.
func (c Catalog) TotalBaselineMinutes() float64 {
	total := 0.0
	for _, t := range c.Tasks {
		total += t.EstimatedHumanMinutes
	}
	return total
}

// ImplementableBaselineMinutes sums EstimatedHumanMinutes across implementable tasks only.
func (c Catalog) ImplementableBaselineMinutes() float64 {
	total := 0.0
	for _, t := range c.Tasks {
		if t.IsImplementable() {
			total += t.EstimatedHumanMinutes
		}
	}
	return total
}

type catalogFilePayload struct {
	SchemaVersion string     `json:"schema_version"`
	Tasks         []TaskSpec `json:"tasks"`
}

// LoadCatalog loads and validates the 10-task benchmark catalog from tasksDir
// (defaulting to "benchmark/tasks"). It supports either a unified catalog.json
// file or individual per-task *.json files, sorts tasks deterministically by ID,
// and enforces the SMA-158 / SH0-04 distribution (8 implementable + 2 special:
// 1 ambiguous and 1 blocked).
func LoadCatalog(tasksDir string) (Catalog, error) {
	if strings.TrimSpace(tasksDir) == "" {
		tasksDir = DefaultTasksDir
	}

	info, err := os.Stat(tasksDir)
	if err != nil {
		return Catalog{}, fmt.Errorf("%w: stat tasks dir %q: %v", ErrInvalidCatalog, tasksDir, err)
	}
	if !info.IsDir() {
		return Catalog{}, fmt.Errorf("%w: %q is not a directory", ErrInvalidCatalog, tasksDir)
	}

	var (
		schemaVersion string
		tasks         []TaskSpec
	)

	catalogPath := filepath.Join(tasksDir, "catalog.json")
	if _, statErr := os.Stat(catalogPath); statErr == nil {
		raw, readErr := os.ReadFile(catalogPath)
		if readErr != nil {
			return Catalog{}, fmt.Errorf("%w: read %q: %v", ErrInvalidCatalog, catalogPath, readErr)
		}
		var payload catalogFilePayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return Catalog{}, fmt.Errorf("%w: parse %q: %v", ErrInvalidCatalog, catalogPath, err)
		}
		schemaVersion = payload.SchemaVersion
		tasks = payload.Tasks
	} else {
		entries, readErr := os.ReadDir(tasksDir)
		if readErr != nil {
			return Catalog{}, fmt.Errorf("%w: read dir %q: %v", ErrInvalidCatalog, tasksDir, readErr)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
				continue
			}
			fullPath := filepath.Join(tasksDir, entry.Name())
			raw, err := os.ReadFile(fullPath)
			if err != nil {
				return Catalog{}, fmt.Errorf("%w: read %q: %v", ErrInvalidCatalog, fullPath, err)
			}
			var spec TaskSpec
			if err := json.Unmarshal(raw, &spec); err != nil {
				return Catalog{}, fmt.Errorf("%w: parse %q: %v", ErrInvalidCatalog, fullPath, err)
			}
			tasks = append(tasks, spec)
		}
		schemaVersion = "1.0.0"
	}

	if len(tasks) != ExpectedTaskCount {
		return Catalog{}, fmt.Errorf("%w: expected exactly %d tasks, got %d",
			ErrInvalidCatalog, ExpectedTaskCount, len(tasks))
	}

	seen := make(map[string]struct{}, len(tasks))
	var implCount, ambigCount, blockedCount int

	for i := range tasks {
		if tasks[i].BaselineSource == "" {
			tasks[i].BaselineSource = telemetry.BaselineEstimated
		}
		if err := tasks[i].Validate(); err != nil {
			return Catalog{}, err
		}
		if _, dup := seen[tasks[i].ID]; dup {
			return Catalog{}, fmt.Errorf("%w: duplicate task id %q", ErrInvalidCatalog, tasks[i].ID)
		}
		seen[tasks[i].ID] = struct{}{}

		switch {
		case tasks[i].IsImplementable():
			implCount++
		case tasks[i].Category == telemetry.CategoryAmbiguous:
			ambigCount++
		case tasks[i].Category == telemetry.CategoryBlocked:
			blockedCount++
		}
	}

	if implCount != ExpectedImplementableCount {
		return Catalog{}, fmt.Errorf("%w: expected exactly %d implementable tasks, got %d",
			ErrInvalidCatalog, ExpectedImplementableCount, implCount)
	}
	if ambigCount+blockedCount != ExpectedSpecialCount || ambigCount != 1 || blockedCount != 1 {
		return Catalog{}, fmt.Errorf("%w: expected exactly 2 special tasks (1 ambiguous, 1 blocked), got ambiguous=%d blocked=%d",
			ErrInvalidCatalog, ambigCount, blockedCount)
	}

	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].ID < tasks[j].ID
	})

	if schemaVersion == "" {
		schemaVersion = "1.0.0"
	}

	return Catalog{
		SchemaVersion: schemaVersion,
		SourceDir:     filepath.Clean(tasksDir),
		Tasks:         tasks,
	}, nil
}
