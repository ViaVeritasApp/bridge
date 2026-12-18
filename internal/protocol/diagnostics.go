package protocol

import "time"

// Limits of the diagnostics.
const (
	// DiagnosticsAtOnce is how many diagnostics run at once; one more is refused.
	DiagnosticsAtOnce = 2
	DiagnosticTimeout = 20 * time.Second
	// UpdatesCheckTimeout is updates.check's, which reads the package manager's cache.
	UpdatesCheckTimeout = 60 * time.Second
	// SnapshotMaxProcesses is the most processes process.snapshot lists, the busiest first.
	SnapshotMaxProcesses = 2000
	// ServiceNameMax is the longest service name service.status takes.
	ServiceNameMax = 255
)

// PostureCollectParams are posture.collect's: the kinds to collect, every one when empty.
type PostureCollectParams struct {
	Kinds []PostureKind `json:"kinds,omitempty"`
}

// ServiceStatusParams are service.status's.
type ServiceStatusParams struct {
	Name string `json:"name"`
}

// AgentHealth is agent.health's result: the bridge itself.
type AgentHealth struct {
	Version        string     `json:"version"`
	Protocol       int        `json:"protocol"`
	OS             string     `json:"os"`
	Arch           string     `json:"arch"`
	StartedAt      time.Time  `json:"started_at"`
	ConnectedSince *time.Time `json:"connected_since"`
	// Reconnects is how often the socket connected again since the bridge started.
	Reconnects int             `json:"reconnects"`
	RunAs      string          `json:"run_as"`
	Features   map[string]bool `json:"features"`
	Update     *HealthUpdate   `json:"update,omitempty"`
	Queued     HealthQueued    `json:"queued"`
	LastError  *HealthError    `json:"last_error,omitempty"`
}

// HealthUpdate is an update under way, or the last one that failed.
type HealthUpdate struct {
	Phase   string `json:"phase"`
	Version string `json:"version,omitempty"`
}

// HealthQueued is what waits to be sent to ViaVeritas.
type HealthQueued struct {
	Metrics   int `json:"metrics"`
	Telemetry int `json:"telemetry"`
}

type HealthError struct {
	At      time.Time `json:"at"`
	Message string    `json:"message"`
}

// InventoryCollected is inventory.collect's result. Sent is false when
// ViaVeritas has this inventory already.
type InventoryCollected struct {
	Sent bool   `json:"sent"`
	Hash string `json:"hash"`
}

// PostureCollected is posture.collect's result, one entry per kind asked for.
type PostureCollected struct {
	Kinds []PostureCollectedKind `json:"kinds"`
}

// PostureCollectedKind is what collecting one kind came to: sent, unchanged
// since the last one ViaVeritas has, or unavailable (the computer can't tell
// it, it may not be collected now, or it didn't finish in time). None of the
// three: it was collected and changed, but the socket didn't take it.
type PostureCollectedKind struct {
	Kind        PostureKind `json:"kind"`
	Sent        bool        `json:"sent"`
	Unchanged   bool        `json:"unchanged"`
	Unavailable bool        `json:"unavailable"`
}

// ProcessSnapshot is process.snapshot's result. Command lines are never read.
type ProcessSnapshot struct {
	Processes []SnapshotProcess `json:"processes"`
	Total     int               `json:"total"`
	Truncated bool              `json:"truncated"`
}

type SnapshotProcess struct {
	PID  int32  `json:"pid"`
	PPID int32  `json:"ppid"`
	Name string `json:"name"`
	Exe  string `json:"exe,omitempty"`
	// User only with inventory_personal.
	User       string     `json:"user,omitempty"`
	CPUPercent float64    `json:"cpu_percent"`
	RSS        uint64     `json:"rss"`
	Threads    int32      `json:"threads"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	// Status is running, sleep, idle, stop, zombie, wait, lock or blocked;
	// unknown where the system doesn't say (Windows).
	Status string `json:"status"`
}

// ServiceManager is what runs a computer's services.
type ServiceManager string

const (
	ServiceSystemd ServiceManager = "systemd"
	ServiceLaunchd ServiceManager = "launchd"
	ServiceWindows ServiceManager = "windows"
)

// ServiceStatus is service.status's result. A service that isn't there is
// Installed false, not a refusal.
type ServiceStatus struct {
	Name      string         `json:"name"`
	Manager   ServiceManager `json:"manager"`
	Installed bool           `json:"installed"`
	Running   bool           `json:"running"`
	// Enabled: it starts with the computer.
	Enabled     bool       `json:"enabled"`
	PID         *int32     `json:"pid,omitempty"`
	Since       *time.Time `json:"since,omitempty"`
	Description string     `json:"description,omitempty"`
	ExitCode    *int       `json:"exit_code,omitempty"`
}
