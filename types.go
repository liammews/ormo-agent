package main

import "time"

const AgentVersion = "0.9.0"

type HeartbeatPayload struct {
	DeviceID     string         `json:"deviceId"`
	Hostname     string         `json:"hostname"`
	OS           string         `json:"os"`
	Platform     string         `json:"platform,omitempty"`
	Arch         string         `json:"arch"`
	AgentVersion string         `json:"agentVersion"`
	RecordedAt   string         `json:"recordedAt"`
	UptimeSec    uint64         `json:"uptimeSec"`
	CPU          CPUMetrics     `json:"cpu"`
	Memory       MemoryMetrics  `json:"memory"`
	Disks        []DiskSample   `json:"disks"`
	Network      NetworkMetrics `json:"network"`
	// GPU is the primary GPU, kept for older ingest servers; GPUs lists every GPU.
	GPU          *GPUSample        `json:"gpu,omitempty"`
	GPUs         []GPUSample       `json:"gpus,omitempty"`
	Services     []ServiceSample   `json:"services"`
	Containers   []ContainerSample `json:"containers"`
	TopProcesses []ProcessSample   `json:"topProcesses"`
	// Set only on the heartbeat after a package update check.
	Packages *PackageCheck `json:"packages,omitempty"`
	// Batched results from uptime checks assigned to this agent.
	CheckResults []CheckResult `json:"checkResults,omitempty"`
	// What happened since the last heartbeat: reboots, kills, container deaths.
	Events []MachineEvent `json:"events,omitempty"`
	// systemd units in the failed state; nil where there's no systemd.
	FailedUnits *[]string `json:"failedUnits,omitempty"`
}

type AssignedCheck struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Target         string `json:"target"`
	IntervalSec    int    `json:"intervalSec"`
	TimeoutMs      int    `json:"timeoutMs"`
	ExpectedStatus *int   `json:"expectedStatus,omitempty"`
	Keyword        string `json:"keyword,omitempty"`
	SSLWarnDays    int    `json:"sslWarnDays,omitempty"`
}

type CheckResult struct {
	CheckID      string  `json:"checkId"`
	CheckedAt    string  `json:"checkedAt"`
	OK           bool    `json:"ok"`
	ResponseMs   *int    `json:"responseMs,omitempty"`
	StatusCode   *int    `json:"statusCode,omitempty"`
	Error        string  `json:"error,omitempty"`
	SSLExpiresAt *string `json:"sslExpiresAt,omitempty"`
}

// CollectionSettings mirrors the workspace's Settings → Data collection. The
// ingest server returns it on every heartbeat (and drops disabled data itself).
type CollectionSettings struct {
	Processes  bool `json:"processes"`
	Services   bool `json:"services"`
	Containers bool `json:"containers"`
	Packages   bool `json:"packages"`
	// Reboots, out-of-memory kills, failed units and container deaths. A pointer: Ormo
	// before 0.9.0 doesn't send it, and then it's on.
	Events *bool `json:"events,omitempty"`
}

// EventsOn reports whether events are collected.
func (s CollectionSettings) EventsOn() bool { return s.Events == nil || *s.Events }

// Until the first reply arrives, behave as before (everything on); ingest drops
// anything the workspace has turned off.
var defaultCollection = CollectionSettings{Processes: true, Services: true, Containers: true, Packages: true}

type ContainerSample struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Image         string   `json:"image"`
	State         string   `json:"state"`
	Status        string   `json:"status"`
	Health        string   `json:"health"`
	CPUPct        float64  `json:"cpuPct"`
	MemUsedBytes  uint64   `json:"memUsedBytes"`
	MemLimitBytes uint64   `json:"memLimitBytes"`
	NetRxBps      float64  `json:"netRxBps"`
	NetTxBps      float64  `json:"netTxBps"`
	Ports         []string `json:"ports"`
}

type ServiceSample struct {
	Name      string  `json:"name"`
	Category  string  `json:"category"`
	Instances int     `json:"instances"`
	CPUPct    float64 `json:"cpuPct"`
	RSSBytes  uint64  `json:"rssBytes"`
}

type CPUMetrics struct {
	Model    string   `json:"model,omitempty"`
	Cores    int      `json:"cores"`
	UsagePct float64  `json:"usagePct"`
	Load1    float64  `json:"load1"`
	Load5    float64  `json:"load5"`
	Load15   float64  `json:"load15"`
	TempC    *float64 `json:"tempC,omitempty"`
	// Usage per logical core, in core order.
	PerCorePct []float64 `json:"perCorePct,omitempty"`
}

type MemoryMetrics struct {
	TotalBytes     uint64  `json:"totalBytes"`
	UsedBytes      uint64  `json:"usedBytes"`
	AvailableBytes uint64  `json:"availableBytes"`
	UsedPct        float64 `json:"usedPct"`
	SwapTotalBytes uint64  `json:"swapTotalBytes"`
	SwapUsedBytes  uint64  `json:"swapUsedBytes"`
	// Page cache and buffers (reclaimable), where the OS reports them.
	CacheBytes *uint64 `json:"cacheBytes,omitempty"`
}

type DiskSample struct {
	Mount      string  `json:"mount"`
	FSType     string  `json:"fsType,omitempty"`
	TotalBytes uint64  `json:"totalBytes"`
	UsedBytes  uint64  `json:"usedBytes"`
	UsedPct    float64 `json:"usedPct"`
	ReadBps    float64 `json:"readBps"`
	WriteBps   float64 `json:"writeBps"`
}

type NetworkMetrics struct {
	RxBps        float64 `json:"rxBps"`
	TxBps        float64 `json:"txBps"`
	RxTotalBytes uint64  `json:"rxTotalBytes"`
	TxTotalBytes uint64  `json:"txTotalBytes"`
}

type GPUSample struct {
	Name          string   `json:"name"`
	UtilPct       *float64 `json:"utilPct,omitempty"`
	TempC         *float64 `json:"tempC,omitempty"`
	PowerW        *float64 `json:"powerW,omitempty"`
	MemUsedBytes  *uint64  `json:"memUsedBytes,omitempty"`
	MemTotalBytes *uint64  `json:"memTotalBytes,omitempty"`
}

type ProcessSample struct {
	PID      int32   `json:"pid"`
	Name     string  `json:"name"`
	CPUPct   float64 `json:"cpuPct"`
	MemPct   float64 `json:"memPct"`
	RSSBytes uint64  `json:"rssBytes"`
	// No command line: other programs' arguments can hold secrets, so they never leave
	// the machine (services.go reads a few locally to recognise LLM servers).
}

type PlatformTelemetry struct {
	CPUTempC *float64
	// GPUs, primary first.
	GPUs []GPUSample
}

type Config struct {
	Endpoint      string
	Token         string
	DeviceID      string
	Interval      time.Duration
	TopProcesses  int
	ServiceAction string
	Once          bool
	NoChecks      bool
	// Enrolment: redeem InstallCode once and keep the token in StateDir/token.
	InstallCode string
	StateDir    string
	Name        string
	// Enrol only: redeem the code, save the token and exit (for --no-service installs).
	Enrol bool
	// The token came from -token on the command line, where `ps` shows it.
	TokenOnCommandLine bool
	// The endpoint came from -endpoint or ORMO_ENDPOINT rather than the default.
	EndpointSet bool
	// `ormo-agent update`: install the release Ormo hands out, then restart the service.
	Update bool
	// -version: print the version and exit.
	Version bool
}
