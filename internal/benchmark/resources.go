package benchmark

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/g-latam/fragua/internal/telemetry"
)

const (
	// EnergyMethodWallWatts identifies the declared estimation methodology:
	// wall-clock duration multiplied by a user-declared assumed host power draw (watts).
	EnergyMethodWallWatts = "wall_time_x_assumed_host_watts"

	// EnergyDisclosureNote explicitly flags that energy numbers are software estimates
	// rather than hardware power-meter measurements.
	EnergyDisclosureNote = "estimated_from_wall_time_and_assumed_watts_not_hardware_meter"

	// EnergyUndeclaredNote explicitly documents that no energy estimate was fabricated
	// when no host power draw assumption was declared.
	EnergyUndeclaredNote = "not_estimated_no_declared_host_power_watts"
)

// EnergyEstimate records an optional declared-method energy estimate with explicit
// methodology and partial/non-hardware-meter disclosure.
type EnergyEstimate struct {
	Declared              bool    `json:"declared"`
	EnergyMethod          string  `json:"energy_method,omitempty"`
	AssumedHostPowerWatts float64 `json:"assumed_host_power_watts,omitempty"`
	EstimatedWh           float64 `json:"estimated_wh"`
	EstimatedKWh          float64 `json:"estimated_kwh"`
	Partial               bool    `json:"partial"`
	Note                  string  `json:"note"`
}

// ResourceSnapshot captures local host CPU, memory, workspace disk usage, wall-clock
// duration, and optional declared-method energy estimation for a single task or window.
type ResourceSnapshot struct {
	Timestamp       time.Time      `json:"timestamp"`
	WallDuration    time.Duration  `json:"wall_duration"`
	WallDurationSec float64        `json:"wall_duration_sec"`
	UserCPUSec      float64        `json:"user_cpu_sec"`
	SystemCPUSec    float64        `json:"system_cpu_sec"`
	TotalCPUSec     float64        `json:"total_cpu_sec"`
	CPUPercent      float64        `json:"cpu_percent"`
	GoHeapAllocMiB  float64        `json:"go_heap_alloc_mib"`
	GoSysMiB        float64        `json:"go_sys_mib"`
	MaxRSSMiB       float64        `json:"max_rss_mib"`
	WorkspaceBytes  int64          `json:"workspace_bytes"`
	WorkspaceMiB    float64        `json:"workspace_mib"`
	Energy          EnergyEstimate `json:"energy"`
}

// ToTelemetrySample converts a ResourceSnapshot into a validated telemetry.ResourceSample.
// When Energy.Declared is false, EstimatedWatts and EnergyMethod remain zero/empty so
// telemetry never records a silent energy estimate.
func (s ResourceSnapshot) ToTelemetrySample() telemetry.ResourceSample {
	memMiB := s.MaxRSSMiB
	if s.GoHeapAllocMiB > memMiB {
		memMiB = s.GoHeapAllocMiB
	}
	sample := telemetry.ResourceSample{
		Timestamp:   s.Timestamp.UTC(),
		CPUPercent:  clampNonNegativeFinite(s.CPUPercent),
		MemoryMiB:   clampNonNegativeFinite(memMiB),
		DiskMiB:     clampNonNegativeFinite(s.WorkspaceMiB),
		DurationSec: clampNonNegativeFinite(s.WallDurationSec),
	}
	if s.Energy.Declared && s.Energy.AssumedHostPowerWatts > 0 && strings.TrimSpace(s.Energy.EnergyMethod) != "" {
		sample.EstimatedWatts = s.Energy.AssumedHostPowerWatts
		sample.EnergyMethod = s.Energy.EnergyMethod
	}
	return sample
}

// ResourceSummary aggregates per-task ResourceSnapshots across a full benchmark run.
type ResourceSummary struct {
	TaskSamples          int            `json:"task_samples"`
	TotalWallDurationSec float64        `json:"total_wall_duration_sec"`
	TotalUserCPUSec      float64        `json:"total_user_cpu_sec"`
	TotalSystemCPUSec    float64        `json:"total_system_cpu_sec"`
	TotalCPUSec          float64        `json:"total_cpu_sec"`
	MaxCPUPercent        float64        `json:"max_cpu_percent"`
	MaxGoHeapAllocMiB    float64        `json:"max_go_heap_alloc_mib"`
	MaxRSSMiB            float64        `json:"max_rss_mib"`
	MaxWorkspaceBytes    int64          `json:"max_workspace_bytes"`
	MaxWorkspaceMiB      float64        `json:"max_workspace_mib"`
	Energy               EnergyEstimate `json:"energy"`
}

// ResourceMark holds the starting point-in-time counters for a ResourceSampler window.
type ResourceMark struct {
	startedAt time.Time
	self      syscall.Rusage
	children  syscall.Rusage
}

// ResourceSampler measures Go runtime memory, POSIX rusage CPU/RSS (self + children),
// workspace disk usage, and optional declared-method energy estimates using Go stdlib only.
type ResourceSampler struct {
	AssumedHostPowerWatts float64
	EnergyMethod          string
	Clock                 func() time.Time
}

// NewResourceSampler builds a ResourceSampler. When assumedHostPowerWatts > 0,
// energy is estimated using energyMethod (defaulting to EnergyMethodWallWatts)
// and annotated with EnergyDisclosureNote. When assumedHostPowerWatts <= 0, no
// energy estimate is computed and Partial is set to true.
func NewResourceSampler(assumedHostPowerWatts float64, energyMethod string) *ResourceSampler {
	if math.IsNaN(assumedHostPowerWatts) || math.IsInf(assumedHostPowerWatts, 0) || assumedHostPowerWatts < 0 {
		assumedHostPowerWatts = 0
	}
	method := strings.TrimSpace(energyMethod)
	if assumedHostPowerWatts > 0 && method == "" {
		method = EnergyMethodWallWatts
	}
	return &ResourceSampler{
		AssumedHostPowerWatts: assumedHostPowerWatts,
		EnergyMethod:          method,
		Clock:                 func() time.Time { return time.Now().UTC() },
	}
}

func (s *ResourceSampler) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

// Begin records starting wall-clock time and self/children rusage counters.
func (s *ResourceSampler) Begin(_ string) ResourceMark {
	var selfRU, childRU syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &selfRU)
	_ = syscall.Getrusage(syscall.RUSAGE_CHILDREN, &childRU)
	return ResourceMark{
		startedAt: s.now(),
		self:      selfRU,
		children:  childRU,
	}
}

// End closes a ResourceMark window and produces a complete ResourceSnapshot.
func (s *ResourceSampler) End(mark ResourceMark, workspaceDir string) ResourceSnapshot {
	finishedAt := s.now()
	wall := finishedAt.Sub(mark.startedAt)
	if wall < 0 {
		wall = 0
	}
	wallSec := wall.Seconds()

	var selfEnd, childEnd syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &selfEnd)
	_ = syscall.Getrusage(syscall.RUSAGE_CHILDREN, &childEnd)

	userSec := deltaTimevalSec(mark.self.Utime, selfEnd.Utime) + deltaTimevalSec(mark.children.Utime, childEnd.Utime)
	sysSec := deltaTimevalSec(mark.self.Stime, selfEnd.Stime) + deltaTimevalSec(mark.children.Stime, childEnd.Stime)
	totalCPUSec := userSec + sysSec

	cpuPct := 0.0
	if wallSec > 0 && totalCPUSec > 0 {
		cpuPct = (totalCPUSec / wallSec) * 100.0
	}

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	goHeapMiB := float64(mem.HeapAlloc) / (1024.0 * 1024.0)
	goSysMiB := float64(mem.Sys) / (1024.0 * 1024.0)

	maxRSSRaw := selfEnd.Maxrss
	if childEnd.Maxrss > maxRSSRaw {
		maxRSSRaw = childEnd.Maxrss
	}
	maxRSSMiB := rusageMaxRSSToMiB(maxRSSRaw)

	wsBytes := directorySizeBytes(workspaceDir)
	wsMiB := float64(wsBytes) / (1024.0 * 1024.0)

	energy := computeEnergyEstimate(wallSec, s.AssumedHostPowerWatts, s.EnergyMethod)

	return ResourceSnapshot{
		Timestamp:       finishedAt,
		WallDuration:    wall,
		WallDurationSec: clampNonNegativeFinite(wallSec),
		UserCPUSec:      clampNonNegativeFinite(userSec),
		SystemCPUSec:    clampNonNegativeFinite(sysSec),
		TotalCPUSec:     clampNonNegativeFinite(totalCPUSec),
		CPUPercent:      clampNonNegativeFinite(cpuPct),
		GoHeapAllocMiB:  clampNonNegativeFinite(goHeapMiB),
		GoSysMiB:        clampNonNegativeFinite(goSysMiB),
		MaxRSSMiB:       clampNonNegativeFinite(maxRSSMiB),
		WorkspaceBytes:  wsBytes,
		WorkspaceMiB:    clampNonNegativeFinite(wsMiB),
		Energy:          energy,
	}
}

// AggregateResources combines per-task ResourceSnapshots into a run-level ResourceSummary.
func AggregateResources(snapshots []ResourceSnapshot) ResourceSummary {
	summary := ResourceSummary{
		TaskSamples: len(snapshots),
	}
	if len(snapshots) == 0 {
		summary.Energy = EnergyEstimate{
			Declared: false,
			Partial:  true,
			Note:     EnergyUndeclaredNote,
		}
		return summary
	}

	var (
		anyDeclared   bool
		anyUndeclared bool
		energyMethod  string
		assumedWatts  float64
		totalWh       float64
		totalKWh      float64
	)

	for _, snap := range snapshots {
		summary.TotalWallDurationSec += snap.WallDurationSec
		summary.TotalUserCPUSec += snap.UserCPUSec
		summary.TotalSystemCPUSec += snap.SystemCPUSec
		summary.TotalCPUSec += snap.TotalCPUSec
		if snap.CPUPercent > summary.MaxCPUPercent {
			summary.MaxCPUPercent = snap.CPUPercent
		}
		if snap.GoHeapAllocMiB > summary.MaxGoHeapAllocMiB {
			summary.MaxGoHeapAllocMiB = snap.GoHeapAllocMiB
		}
		if snap.MaxRSSMiB > summary.MaxRSSMiB {
			summary.MaxRSSMiB = snap.MaxRSSMiB
		}
		if snap.WorkspaceBytes > summary.MaxWorkspaceBytes {
			summary.MaxWorkspaceBytes = snap.WorkspaceBytes
			summary.MaxWorkspaceMiB = snap.WorkspaceMiB
		}
		if snap.Energy.Declared {
			anyDeclared = true
			if energyMethod == "" {
				energyMethod = snap.Energy.EnergyMethod
			}
			if assumedWatts == 0 {
				assumedWatts = snap.Energy.AssumedHostPowerWatts
			}
			totalWh += snap.Energy.EstimatedWh
			totalKWh += snap.Energy.EstimatedKWh
			if snap.Energy.Partial {
				anyUndeclared = true
			}
		} else {
			anyUndeclared = true
		}
	}

	if anyDeclared {
		summary.Energy = EnergyEstimate{
			Declared:              true,
			EnergyMethod:          energyMethod,
			AssumedHostPowerWatts: assumedWatts,
			EstimatedWh:           clampNonNegativeFinite(totalWh),
			EstimatedKWh:          clampNonNegativeFinite(totalKWh),
			Partial:               anyUndeclared,
			Note:                  EnergyDisclosureNote,
		}
	} else {
		summary.Energy = EnergyEstimate{
			Declared: false,
			Partial:  true,
			Note:     EnergyUndeclaredNote,
		}
	}

	return summary
}

func computeEnergyEstimate(wallSec, assumedWatts float64, method string) EnergyEstimate {
	if assumedWatts <= 0 || math.IsNaN(assumedWatts) || math.IsInf(assumedWatts, 0) {
		return EnergyEstimate{
			Declared: false,
			Partial:  true,
			Note:     EnergyUndeclaredNote,
		}
	}
	if strings.TrimSpace(method) == "" {
		method = EnergyMethodWallWatts
	}
	wh := assumedWatts * (clampNonNegativeFinite(wallSec) / 3600.0)
	kwh := wh / 1000.0
	return EnergyEstimate{
		Declared:              true,
		EnergyMethod:          method,
		AssumedHostPowerWatts: assumedWatts,
		EstimatedWh:           clampNonNegativeFinite(wh),
		EstimatedKWh:          clampNonNegativeFinite(kwh),
		Partial:               false,
		Note:                  EnergyDisclosureNote,
	}
}

func deltaTimevalSec(start, end syscall.Timeval) float64 {
	s := float64(start.Sec) + float64(start.Usec)/1e6
	e := float64(end.Sec) + float64(end.Usec)/1e6
	if e <= s {
		return 0
	}
	return e - s
}

func rusageMaxRSSToMiB(maxrss int64) float64 {
	if maxrss <= 0 {
		return 0
	}
	// On macOS (darwin), rusage.Maxrss is reported in bytes; on Linux/BSDs it is in KiB.
	if runtime.GOOS == "darwin" {
		return float64(maxrss) / (1024.0 * 1024.0)
	}
	return float64(maxrss) / 1024.0
}

func directorySizeBytes(dir string) int64 {
	if strings.TrimSpace(dir) == "" {
		return 0
	}
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if info, statErr := d.Info(); statErr == nil && info.Size() > 0 {
			total += info.Size()
		}
		return nil
	})
	return total
}

func clampNonNegativeFinite(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}
