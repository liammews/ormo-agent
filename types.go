package main

import "time"

const AgentVersion = "0.2.0"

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
}

// CollectionSettings mirrors the workspace's Settings → Data collection. The
// ingest server returns it on every heartbeat (and drops disabled data itself).
type CollectionSettings struct {
	Processes  bool `json:"processes"`
	Services   bool `json:"services"`
	Containers bool `json:"containers"`
	Packages   bool `json:"packages"`
}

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
	Cmd      string  `json:"cmd,omitempty"`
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
}
