package main

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	gopsnet "github.com/shirou/gopsutil/v4/net"
	"github.com/shirou/gopsutil/v4/process"
)

type cachedProc struct {
	proc *process.Process
	name string
}

type Collector struct {
	deviceID       string
	collection     CollectionSettings
	topProcs       int
	cpuModel       string
	cpuCores       int
	platform       string
	lastNetTime    time.Time
	lastNetModTime time.Time
	lastRxBytes    uint64
	lastTxBytes    uint64
	lastRxBps      float64
	lastTxBps      float64
	lastDiskTime   time.Time
	lastReadB      uint64
	lastWriteB     uint64
	procCache      map[int32]*cachedProc
	lastProcsTime  time.Time
	lastTopProcs   []ProcessSample
	lastServices   []ServiceSample
	docker         *DockerCollector
	lastDockerTime time.Time
	lastContainers []ContainerSample
	gpu            *gpuTracker
}

func NewCollector(cfg Config) *Collector {
	c := &Collector{
		deviceID:   cfg.DeviceID,
		collection: defaultCollection,
		topProcs:   cfg.TopProcesses,
		cpuCores:   runtime.NumCPU(),
		procCache:  make(map[int32]*cachedProc),
		docker:     NewDockerCollector(),
		gpu:        newGPUTracker(),
	}

	if infos, err := cpu.Info(); err == nil && len(infos) > 0 {
		c.cpuModel = strings.TrimSpace(infos[0].ModelName)
	}
	if count, err := cpu.Counts(true); err == nil && count > 0 {
		c.cpuCores = count
	}
	c.platform = platformLabel()

	// Prime non-blocking CPU percent & network/disk counters
	_, _ = cpu.Percent(0, false)
	_, _ = cpu.Percent(0, true)
	now := time.Now()
	if rx, tx, modTime, ok := readNetTotals(); ok {
		c.lastNetTime = now
		c.lastNetModTime = modTime
		c.lastRxBytes = rx
		c.lastTxBytes = tx
	}
	if rb, wb, ok := readDiskIOTotals(); ok {
		c.lastDiskTime = now
		c.lastReadB = rb
		c.lastWriteB = wb
	}

	return c
}

// SetCollection applies the workspace's data collection settings to the next Collect.
// ContainerDeaths: containers that crashed or ran out of memory since the last call.
func (c *Collector) ContainerDeaths(ctx context.Context, now time.Time) []MachineEvent {
	return c.docker.ContainerDeaths(ctx, now)
}

func (c *Collector) SetCollection(s CollectionSettings) {
	c.collection = s
}

func (c *Collector) Collect(ctx context.Context) HeartbeatPayload {
	now := time.Now().UTC()
	hostname := reportedHostname()

	var uptime uint64
	if u, err := host.UptimeWithContext(ctx); err == nil {
		uptime = u
	}

	cpuUsage := 0.0
	if pcts, err := cpu.PercentWithContext(ctx, 0, false); err == nil && len(pcts) > 0 {
		cpuUsage = clampPct(pcts[0])
	}
	var perCore []float64
	if pcts, err := cpu.PercentWithContext(ctx, 0, true); err == nil && len(pcts) > 0 && len(pcts) <= 512 {
		perCore = make([]float64, len(pcts))
		for i, v := range pcts {
			perCore[i] = round2(clampPct(v))
		}
	}

	var load1, load5, load15 float64
	if avg, err := load.AvgWithContext(ctx); err == nil && avg != nil {
		load1 = round2(avg.Load1)
		load5 = round2(avg.Load5)
		load15 = round2(avg.Load15)
	}

	memMetrics := MemoryMetrics{}
	if vm, err := mem.VirtualMemoryWithContext(ctx); err == nil && vm != nil {
		memMetrics.TotalBytes = vm.Total
		memMetrics.UsedBytes = vm.Used
		memMetrics.AvailableBytes = vm.Available
		memMetrics.UsedPct = clampPct(vm.UsedPercent)
		// Linux reports buffers and page cache (gopsutil folds SReclaimable into Cached).
		if runtime.GOOS == "linux" {
			cache := vm.Buffers + vm.Cached
			memMetrics.CacheBytes = &cache
		}
	}
	if sw, err := mem.SwapMemoryWithContext(ctx); err == nil && sw != nil {
		memMetrics.SwapTotalBytes = sw.Total
		memMetrics.SwapUsedBytes = sw.Used
	}

	readBps, writeBps := c.sampleDiskIO(now)
	disks := collectDisks(ctx, readBps, writeBps)
	netMetrics := c.sampleNetwork(now)
	platformTel := c.collectPlatformTelemetry(ctx, c.cpuModel, memMetrics.TotalBytes)
	gpus := sanitiseGPUs(platformTel.GPUs)

	topProcs := []ProcessSample{}
	services := []ServiceSample{}
	// One process scan feeds both lists; skip it when neither is wanted.
	if c.topProcs > 0 && (c.collection.Processes || c.collection.Services) {
		if c.lastProcsTime.IsZero() || now.Sub(c.lastProcsTime) >= 4*time.Second {
			c.lastTopProcs, c.lastServices = c.collectProcessesAndServices(ctx, c.topProcs, memMetrics.TotalBytes)
			c.lastProcsTime = now
		}
		if c.collection.Processes {
			topProcs = c.lastTopProcs
		}
		if c.collection.Services {
			services = c.lastServices
		}
	}

	containers := []ContainerSample{}
	if c.docker != nil && c.collection.Containers {
		if c.lastDockerTime.IsZero() || now.Sub(c.lastDockerTime) >= 6*time.Second {
			c.lastContainers = c.docker.Collect(ctx)
			c.lastDockerTime = now
		}
		if c.lastContainers != nil {
			containers = c.lastContainers
		}
	}

	return HeartbeatPayload{
		DeviceID:     c.deviceID,
		Hostname:     hostname,
		OS:           runtime.GOOS,
		Platform:     c.platform,
		Arch:         runtime.GOARCH,
		AgentVersion: AgentVersion,
		RecordedAt:   now.Format(time.RFC3339Nano),
		UptimeSec:    uptime,
		CPU: CPUMetrics{
			Model:      c.cpuModel,
			Cores:      c.cpuCores,
			UsagePct:   cpuUsage,
			Load1:      load1,
			Load5:      load5,
			Load15:     load15,
			TempC:      platformTel.CPUTempC,
			PerCorePct: perCore,
		},
		Memory:       memMetrics,
		Disks:        disks,
		Network:      netMetrics,
		GPU:          primaryGPU(gpus),
		GPUs:         gpus,
		Services:     services,
		Containers:   containers,
		TopProcesses: topProcs,
	}
}

func (c *Collector) sampleNetwork(now time.Time) NetworkMetrics {
	rx, tx, modTime, ok := readNetTotals()
	if !ok {
		return NetworkMetrics{}
	}

	// If reading from a sidecar-copied net/dev file whose mtime has not advanced
	// yet, hold the last measured rate rather than emitting a spurious 0 B/s dip.
	if !modTime.IsZero() && !c.lastNetModTime.IsZero() && modTime.Equal(c.lastNetModTime) {
		return NetworkMetrics{
			RxBps:        c.lastRxBps,
			TxBps:        c.lastTxBps,
			RxTotalBytes: rx,
			TxTotalBytes: tx,
		}
	}

	var rxBps, txBps float64
	if !c.lastNetTime.IsZero() {
		sampleAt := now
		prevAt := c.lastNetTime
		if !modTime.IsZero() && !c.lastNetModTime.IsZero() && modTime.After(c.lastNetModTime) {
			sampleAt = modTime
			prevAt = c.lastNetModTime
		}
		dt := sampleAt.Sub(prevAt).Seconds()
		if dt > 0 {
			if rx >= c.lastRxBytes {
				rxBps = float64(rx-c.lastRxBytes) / dt
			}
			if tx >= c.lastTxBytes {
				txBps = float64(tx-c.lastTxBytes) / dt
			}
		}
	}

	c.lastNetTime = now
	c.lastNetModTime = modTime
	c.lastRxBytes = rx
	c.lastTxBytes = tx
	c.lastRxBps = round2(rxBps)
	c.lastTxBps = round2(txBps)

	return NetworkMetrics{
		RxBps:        c.lastRxBps,
		TxBps:        c.lastTxBps,
		RxTotalBytes: rx,
		TxTotalBytes: tx,
	}
}

func (c *Collector) sampleDiskIO(now time.Time) (float64, float64) {
	rb, wb, ok := readDiskIOTotals()
	if !ok {
		return 0, 0
	}

	var readBps, writeBps float64
	if !c.lastDiskTime.IsZero() {
		dt := now.Sub(c.lastDiskTime).Seconds()
		if dt > 0 {
			if rb >= c.lastReadB {
				readBps = float64(rb-c.lastReadB) / dt
			}
			if wb >= c.lastWriteB {
				writeBps = float64(wb-c.lastWriteB) / dt
			}
		}
	}

	c.lastDiskTime = now
	c.lastReadB = rb
	c.lastWriteB = wb
	return round2(readBps), round2(writeBps)
}

func readNetTotals() (uint64, uint64, time.Time, bool) {
	if customPath := strings.TrimSpace(os.Getenv("ORMO_NET_DEV_PATH")); customPath != "" {
		return readNetDevFile(customPath)
	}
	counters, err := gopsnet.IOCounters(true)
	if err != nil {
		return 0, 0, time.Time{}, false
	}
	var rx, tx uint64
	for _, nic := range counters {
		if isLoopbackOrVirtual(nic.Name) {
			continue
		}
		rx += nic.BytesRecv
		tx += nic.BytesSent
	}
	return rx, tx, time.Time{}, true
}

func readNetDevFile(path string) (uint64, uint64, time.Time, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, time.Time{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, time.Time{}, false
	}
	var rx, tx uint64
	for _, line := range strings.Split(string(raw), "\n") {
		idx := strings.Index(line, ":")
		if idx < 0 {
			continue
		}
		name := strings.TrimSpace(line[:idx])
		if name == "" || isLoopbackOrVirtual(name) {
			continue
		}
		fields := strings.Fields(line[idx+1:])
		if len(fields) < 9 {
			continue
		}
		r, err1 := strconv.ParseUint(fields[0], 10, 64)
		t, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 == nil && err2 == nil {
			rx += r
			tx += t
		}
	}
	return rx, tx, info.ModTime(), true
}

func isLoopbackOrVirtual(name string) bool {
	lower := strings.ToLower(name)
	// Linux lo, macOS lo0, Windows "Loopback Pseudo-Interface 1". Not every "lo…":
	// older Windows calls its Ethernet adapter "Local Area Connection".
	return lower == "lo" ||
		strings.HasPrefix(lower, "lo0") ||
		strings.HasPrefix(lower, "loopback") ||
		// Linux container veths, and Windows' Hyper-V and WSL switches ("vEthernet (WSL)").
		strings.HasPrefix(lower, "veth") ||
		strings.HasPrefix(lower, "docker") ||
		strings.HasPrefix(lower, "br-")
}

func readDiskIOTotals() (uint64, uint64, bool) {
	counters, err := disk.IOCounters()
	if err != nil {
		return 0, 0, false
	}
	var rb, wb uint64
	for _, d := range counters {
		rb += d.ReadBytes
		wb += d.WriteBytes
	}
	return rb, wb, true
}

// platformLabel is the OS flavour, e.g. "ubuntu 24.04" or "unraid 7.4.1".
func platformLabel() string {
	if unraidVer := readUnraidVersion(); unraidVer != "" {
		return "unraid " + unraidVer
	}
	if hi, err := host.Info(); err == nil && hi.Platform != "" {
		if hi.PlatformVersion != "" {
			return strings.TrimSpace(hi.Platform + " " + hi.PlatformVersion)
		}
		return strings.TrimSpace(hi.Platform)
	}
	return ""
}

func readUnraidVersion() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	candidates := []string{
		filepath.Join(envOr("HOST_ETC", "/etc"), "unraid-version"),
		"/etc/unraid-version",
	}
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "version=") {
				v := strings.Trim(strings.TrimPrefix(line, "version="), `"' `)
				if v != "" {
					return v
				}
			}
		}
		return "linux"
	}
	return ""
}

func collectDisks(ctx context.Context, totalReadBps, totalWriteBps float64) []DiskSample {
	if fixed, ok := fixedDisks(ctx, totalReadBps, totalWriteBps); ok {
		return fixed
	}
	// Keep what came back even with an error: on Windows the error is a list of
	// warnings, such as a card reader with no card, alongside the drives that did read.
	parts, _ := disk.PartitionsWithContext(ctx, false)

	// Include Unraid shfs (/mnt/user) or explicitly configured disk paths that
	// gopsutil's physical-only partition filter (all=false) excludes.
	allParts, _ := disk.PartitionsWithContext(ctx, true)
	fstypeByMount := make(map[string]string, len(allParts))
	for _, p := range allParts {
		fstypeByMount[p.Mountpoint] = p.Fstype
		if p.Mountpoint == "/mnt/user" || p.Fstype == "fuse.shfs" {
			parts = append(parts, p)
		}
	}

	explicitPrimary := strings.TrimSpace(os.Getenv("ORMO_PRIMARY_DISK"))
	extraMounts := make([]string, 0, 4)
	if explicitPrimary != "" {
		extraMounts = append(extraMounts, explicitPrimary)
	}
	if rawExtra := strings.TrimSpace(os.Getenv("ORMO_EXTRA_DISKS")); rawExtra != "" {
		for _, item := range strings.Split(rawExtra, ",") {
			if m := strings.TrimSpace(item); m != "" {
				extraMounts = append(extraMounts, m)
			}
		}
	}
	if runtime.GOOS == "linux" && readUnraidVersion() != "" {
		if info, err := os.Stat("/mnt/user"); err == nil && info.IsDir() {
			extraMounts = append(extraMounts, "/mnt/user")
		}
	}
	for _, m := range extraMounts {
		ft := fstypeByMount[m]
		if ft == "" {
			ft = "fuse.shfs"
		}
		parts = append(parts, disk.PartitionStat{
			Mountpoint: m,
			Fstype:     ft,
		})
	}

	// On modern macOS APFS, "/" is the read-only Sealed System Volume snapshot (~12 GB),
	// while "/System/Volumes/Data" holds user data inside the shared APFS container.
	hasDarwinDataVol := false
	hasUnraidArray := false
	if runtime.GOOS == "darwin" {
		for _, p := range parts {
			if p.Mountpoint == "/System/Volumes/Data" {
				hasDarwinDataVol = true
				break
			}
		}
	} else if runtime.GOOS == "linux" {
		for _, p := range parts {
			if p.Mountpoint == "/mnt/user" {
				hasUnraidArray = true
				break
			}
		}
	}

	primaryMount := "/"
	if runtime.GOOS == "windows" {
		primaryMount = windowsSystemDrive(os.Getenv)
	}
	if explicitPrimary != "" {
		primaryMount = explicitPrimary
	} else if hasDarwinDataVol {
		primaryMount = "/System/Volumes/Data"
	} else if hasUnraidArray {
		primaryMount = "/mnt/user"
	}

	// Ensure primary root mount is evaluated first so shared-device subvolumes (e.g. btrfs) collapse cleanly.
	sort.SliceStable(parts, func(i, j int) bool {
		pi := parts[i].Mountpoint == primaryMount
		pj := parts[j].Mountpoint == primaryMount
		if pi != pj {
			return pi
		}
		return len(parts[i].Mountpoint) < len(parts[j].Mountpoint)
	})

	seenMount := make(map[string]struct{})
	seenDevice := make(map[string]struct{})
	out := make([]DiskSample, 0, len(parts))

	for _, p := range parts {
		if hasDarwinDataVol && p.Mountpoint == "/" {
			continue
		}
		if p.Mountpoint != primaryMount && skipMount(p.Mountpoint, p.Fstype) {
			continue
		}
		if runtime.GOOS == "darwin" && p.Mountpoint != primaryMount && skipDarwinMount(p.Mountpoint, p.Fstype, p.Opts) {
			continue
		}
		if _, dup := seenMount[p.Mountpoint]; dup {
			continue
		}
		if p.Device != "" && strings.HasPrefix(p.Device, "/dev/") {
			if _, dupDev := seenDevice[p.Device]; dupDev {
				continue
			}
		}
		usage, err := disk.UsageWithContext(ctx, p.Mountpoint)
		if err != nil || usage == nil || usage.Total == 0 {
			continue
		}
		seenMount[p.Mountpoint] = struct{}{}
		if p.Device != "" && strings.HasPrefix(p.Device, "/dev/") {
			seenDevice[p.Device] = struct{}{}
		}

		displayMount := p.Mountpoint
		usedBytes := usage.Used
		usedPct := usage.UsedPercent

		if runtime.GOOS == "darwin" && p.Mountpoint == "/System/Volumes/Data" {
			displayMount = "/"
			// APFS container usage: Total - Free accurately matches macOS Storage / available space.
			if usage.Total >= usage.Free {
				usedBytes = usage.Total - usage.Free
				usedPct = (float64(usedBytes) / float64(usage.Total)) * 100
			}
		}

		sample := DiskSample{
			Mount:      displayMount,
			FSType:     p.Fstype,
			TotalBytes: usage.Total,
			UsedBytes:  usedBytes,
			UsedPct:    clampPct(usedPct),
		}
		isPrimary := p.Mountpoint == primaryMount || (primaryMount == "/System/Volumes/Data" && displayMount == "/")
		if isPrimary {
			sample.ReadBps = totalReadBps
			sample.WriteBps = totalWriteBps
		}
		out = append(out, sample)
	}

	displayPrimary := primaryMount
	if primaryMount == "/System/Volumes/Data" {
		displayPrimary = "/"
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Mount == displayPrimary {
			return true
		}
		if out[j].Mount == displayPrimary {
			return false
		}
		return out[i].TotalBytes > out[j].TotalBytes
	})

	if len(out) > 6 {
		out = out[:6]
	}
	return out
}

func skipMount(mount, fstype string) bool {
	if strings.HasPrefix(mount, "/snap/") ||
		strings.HasPrefix(mount, "/boot") ||
		strings.HasPrefix(mount, "/dev") ||
		strings.HasPrefix(mount, "/etc/") ||
		strings.HasPrefix(mount, "/host/") ||
		strings.HasPrefix(mount, "/proc") ||
		strings.HasPrefix(mount, "/sys") ||
		strings.HasPrefix(mount, "/System/Volumes/VM") ||
		strings.HasPrefix(mount, "/System/Volumes/Preboot") ||
		strings.HasPrefix(mount, "/System/Volumes/Update") ||
		strings.HasPrefix(mount, "/System/Volumes/xarts") ||
		strings.HasPrefix(mount, "/System/Volumes/iSCPreboot") ||
		strings.HasPrefix(mount, "/System/Volumes/Hardware") ||
		strings.HasPrefix(mount, "/System/Volumes/Data/") ||
		strings.HasPrefix(mount, "/private/var/vm") {
		return true
	}
	switch fstype {
	case "squashfs", "tmpfs", "devtmpfs", "devfs", "overlay", "rootfs", "proc", "sysfs", "cgroup", "cgroup2", "autofs", "nullfs",
		// Windows CDs and DVDs.
		"CDFS", "UDF":
		return true
	}
	return false
}

// windowsSystemDrive is the drive Windows runs from, as gopsutil names drives ("C:").
func windowsSystemDrive(getenv func(string) string) string {
	d := strings.TrimRight(strings.TrimSpace(getenv("SystemDrive")), `\/`)
	if len(d) == 2 && d[1] == ':' {
		return strings.ToUpper(d)
	}
	return "C:"
}

// skipDarwinMount drops the volumes macOS mounts for itself or for a moment rather than
// the disks you'd see in Finder: anything Finder hides (nobrowse), Xcode's device and
// simulator volumes, and read-only disk images such as an app's installer .dmg left
// mounted in /Volumes.
func skipDarwinMount(mount, fstype string, opts []string) bool {
	if fstype == "devicefs" ||
		strings.Contains(mount, "/Library/Developer/") ||
		strings.HasPrefix(mount, "/private/var/run/com.apple.security.cryptexd/") ||
		strings.HasPrefix(mount, "/System/Library/AssetsV2/") {
		return true
	}
	readOnly := false
	for _, o := range opts {
		switch o {
		case "nobrowse":
			return true
		case "ro":
			readOnly = true
		}
	}
	// A read-only Mac volume in /Volumes is almost always a disk image. Read-only
	// drives in other formats (an NTFS drive, which macOS mounts read-only) still count.
	return readOnly && strings.HasPrefix(mount, "/Volumes/") && (fstype == "hfs" || fstype == "apfs")
}

type procCandidate struct {
	entry  *cachedProc
	sample ProcessSample
}

func (c *Collector) collectProcessesAndServices(ctx context.Context, limit int, totalMemBytes uint64) ([]ProcessSample, []ServiceSample) {
	pids, err := process.PidsWithContext(ctx)
	if err != nil {
		return []ProcessSample{}, []ServiceSample{}
	}

	alive := make(map[int32]struct{}, len(pids))
	candidates := make([]procCandidate, 0, len(pids))

	for _, pid := range pids {
		alive[pid] = struct{}{}

		entry, ok := c.procCache[pid]
		if !ok {
			p, err := process.NewProcessWithContext(ctx, pid)
			if err != nil {
				continue
			}
			name, err := p.NameWithContext(ctx)
			if err != nil || name == "" {
				continue
			}
			entry = &cachedProc{proc: p, name: name}
			c.procCache[pid] = entry
		}

		cpuPct, err := entry.proc.CPUPercentWithContext(ctx)
		if err != nil || math.IsNaN(cpuPct) {
			cpuPct = 0
		}

		var rss uint64
		if mi, err := entry.proc.MemoryInfoWithContext(ctx); err == nil && mi != nil {
			rss = mi.RSS
		}
		if cpuPct == 0 && rss == 0 {
			continue
		}

		var memPct float64
		if totalMemBytes > 0 && rss > 0 {
			memPct = (float64(rss) / float64(totalMemBytes)) * 100
		}

		candidates = append(candidates, procCandidate{
			entry: entry,
			sample: ProcessSample{
				PID:      pid,
				Name:     entry.name,
				CPUPct:   round2(cpuPct),
				MemPct:   round2(memPct),
				RSSBytes: rss,
			},
		})
	}

	// Evict exited PIDs from the cache.
	for pid := range c.procCache {
		if _, ok := alive[pid]; !ok {
			delete(c.procCache, pid)
		}
	}

	// Detect active AI runtimes & infrastructure services from the same process snapshot.
	services := detectServices(ctx, candidates)

	sort.Slice(candidates, func(i, j int) bool {
		if math.Abs(candidates[i].sample.CPUPct-candidates[j].sample.CPUPct) > 0.2 {
			return candidates[i].sample.CPUPct > candidates[j].sample.CPUPct
		}
		return candidates[i].sample.RSSBytes > candidates[j].sample.RSSBytes
	})

	if len(candidates) > limit {
		top := candidates[:limit:limit]
		// The list is by CPU, so a memory alert could miss the process using the most
		// memory. Add the biggest ones that didn't make it.
		var biggest uint64
		for _, cand := range top {
			biggest = max(biggest, cand.sample.RSSBytes)
		}
		rest := append([]procCandidate(nil), candidates[limit:]...)
		sort.Slice(rest, func(i, j int) bool { return rest[i].sample.RSSBytes > rest[j].sample.RSSBytes })
		for i := 0; i < len(rest) && i < 3 && limit > 0 && rest[i].sample.RSSBytes > biggest; i++ {
			top = append(top, rest[i])
		}
		candidates = top
	}

	// Only return process names and metrics — never transmit full command lines
	// which can contain inline credentials (e.g. database URLs or RTSP passwords).
	out := make([]ProcessSample, 0, len(candidates))
	for _, cand := range candidates {
		out = append(out, cand.sample)
	}
	return out, services
}

func clampPct(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return round2(v)
}

func round2(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*100) / 100
}

// gpuState is the Collector's GPU tracker, made on first use.
func (c *Collector) gpuState() *gpuTracker {
	if c.gpu == nil {
		c.gpu = newGPUTracker()
	}
	return c.gpu
}

// Limits ingest's GPU schema enforces: one bad reading must not get the whole
// heartbeat rejected, nor break json.Marshal (which refuses NaN and ±Inf).
const (
	gpuNameMaxUTF16 = 255       // zod string max() counts UTF-16 code units
	maxSafeInteger  = 1<<53 - 1 // Number.MAX_SAFE_INTEGER
	gpuMinTempC     = -50.0
	gpuMaxTempC     = 200.0
	gpuMaxPowerW    = 5000.0
)

// sanitiseGPUs returns a cleaned copy of gpus, at most maxGPUs long, that ingest
// accepts: readings that can't be right are dropped (nil) rather than sent, and
// utilisation is clamped to 0–100. The input and its pointers are left untouched.
func sanitiseGPUs(gpus []GPUSample) []GPUSample {
	if len(gpus) == 0 {
		return nil
	}
	if len(gpus) > maxGPUs {
		gpus = gpus[:maxGPUs]
	}
	out := make([]GPUSample, 0, len(gpus))
	for _, g := range gpus {
		clean := GPUSample{Name: sanitiseGPUName(g.Name)}
		if v, ok := finite(g.UtilPct); ok {
			v = clampPct(v)
			clean.UtilPct = &v
		}
		if v, ok := finite(g.TempC); ok && v >= gpuMinTempC && v <= gpuMaxTempC {
			v = round2(v)
			clean.TempC = &v
		}
		if v, ok := finite(g.PowerW); ok && v >= 0 && v <= gpuMaxPowerW {
			v = round2(v)
			clean.PowerW = &v
		}
		clean.MemUsedBytes = safeBytes(g.MemUsedBytes)
		clean.MemTotalBytes = safeBytes(g.MemTotalBytes)
		out = append(out, clean)
	}
	return out
}

func finite(p *float64) (float64, bool) {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return 0, false
	}
	return *p, true
}

func safeBytes(p *uint64) *uint64 {
	if p == nil || *p > maxSafeInteger {
		return nil
	}
	v := *p
	return &v
}

// sanitiseGPUName trims the name, falls back to "GPU", and cuts it on a character
// boundary to what ingest allows.
func sanitiseGPUName(name string) string {
	name = strings.TrimSpace(strings.ToValidUTF8(name, "\uFFFD"))
	units := 0
	for i, r := range name {
		n := 1
		if r > 0xFFFF {
			n = 2 // a surrogate pair in JavaScript
		}
		if units+n > gpuNameMaxUTF16 {
			name = strings.TrimSpace(name[:i])
			break
		}
		units += n
	}
	if name == "" {
		return "GPU"
	}
	return name
}

func primaryGPU(gpus []GPUSample) *GPUSample {
	if len(gpus) == 0 {
		return nil
	}
	g := gpus[0]
	return &g
}
