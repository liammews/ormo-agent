//go:build linux

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/sensors"
)

var (
	gpuNameMu    sync.Mutex
	gpuNameCache = map[string]string{}
)

func collectPlatformTelemetry(ctx context.Context, _ string, _ uint64) PlatformTelemetry {
	out := PlatformTelemetry{}
	out.CPUTempC = readLinuxCPUTemp(ctx)
	out.GPUs = readLinuxGPUs(ctx)
	return out
}

func readLinuxCPUTemp(ctx context.Context) *float64 {
	temps, err := sensors.TemperaturesWithContext(ctx)
	if err != nil || len(temps) == 0 {
		return nil
	}

	preferred := []string{"k10temp", "coretemp", "zenpower", "cpu_thermal", "x86_pkg_temp", "acpitz"}
	for _, pref := range preferred {
		for _, t := range temps {
			key := strings.ToLower(t.SensorKey)
			if strings.Contains(key, pref) && t.Temperature > 0 && t.Temperature < 130 {
				v := round2(t.Temperature)
				return &v
			}
		}
	}

	for _, t := range temps {
		if t.Temperature > 0 && t.Temperature < 130 {
			v := round2(t.Temperature)
			return &v
		}
	}
	return nil
}

// readLinuxGPUs lists NVIDIA GPUs first, then AMD ones largest-VRAM first, so the
// primary (first) GPU matches what older agents reported.
func readLinuxGPUs(ctx context.Context) []GPUSample {
	gpus := readNvidiaGPUs(ctx)
	gpus = append(gpus, readAMDGPUs(ctx)...)
	if len(gpus) > 8 {
		gpus = gpus[:8]
	}
	return gpus
}

func readNvidiaGPUs(ctx context.Context) []GPUSample {
	path, err := exec.LookPath("nvidia-smi")
	if err != nil || path == "" {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()

	cmd := exec.CommandContext(
		cctx,
		path,
		"--query-gpu=name,utilization.gpu,temperature.gpu,power.draw,memory.used,memory.total",
		"--format=csv,noheader,nounits",
	)
	raw, err := cmd.Output()
	if err != nil {
		return nil
	}
	var out []GPUSample
	for _, line := range strings.Split(string(raw), "\n") {
		if sample := parseNvidiaLine(strings.TrimSpace(line)); sample != nil {
			out = append(out, *sample)
		}
	}
	return out
}

func parseNvidiaLine(line string) *GPUSample {
	if line == "" {
		return nil
	}
	fields := strings.Split(line, ",")
	if len(fields) < 6 {
		return nil
	}

	sample := &GPUSample{
		Name: strings.TrimSpace(fields[0]),
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(fields[1]), 64); err == nil {
		val := clampPct(v)
		sample.UtilPct = &val
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(fields[2]), 64); err == nil {
		val := round2(v)
		sample.TempC = &val
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(fields[3]), 64); err == nil {
		val := round2(v)
		sample.PowerW = &val
	}
	if v, err := strconv.ParseUint(strings.TrimSpace(fields[4]), 10, 64); err == nil {
		bytes := v * 1024 * 1024
		sample.MemUsedBytes = &bytes
	}
	if v, err := strconv.ParseUint(strings.TrimSpace(fields[5]), 10, 64); err == nil {
		bytes := v * 1024 * 1024
		sample.MemTotalBytes = &bytes
	}
	return sample
}

func readAMDGPUs(ctx context.Context) []GPUSample {
	sysRoot := envOr("HOST_SYS", "/sys")
	cards, err := filepath.Glob(filepath.Join(sysRoot, "class/drm/card[0-9]*/device"))
	if err != nil || len(cards) == 0 {
		return nil
	}

	type amdCard struct {
		dir   string
		total uint64
		slot  string
	}
	var found []amdCard
	seen := map[string]bool{}

	for _, devDir := range cards {
		ueventRaw, err := os.ReadFile(filepath.Join(devDir, "uevent"))
		if err != nil {
			continue
		}
		uevent := string(ueventRaw)
		if !strings.Contains(uevent, "DRIVER=amdgpu") {
			continue
		}

		slot := parseUeventField(uevent, "PCI_SLOT_NAME")
		// card0 and its render nodes can resolve to the same PCI device.
		key := slot
		if key == "" {
			key = devDir
		}
		if seen[key] {
			continue
		}
		seen[key] = true

		totalBytes, ok := readUintFile(filepath.Join(devDir, "mem_info_vram_total"))
		if !ok {
			totalBytes = 0
		}
		found = append(found, amdCard{dir: devDir, total: totalBytes, slot: slot})
	}

	sort.SliceStable(found, func(i, j int) bool { return found[i].total > found[j].total })
	out := make([]GPUSample, 0, len(found))
	for _, card := range found {
		out = append(out, readAMDCard(ctx, card.dir, card.total, card.slot))
	}
	return out
}

func readAMDCard(ctx context.Context, bestCard string, bestTotal uint64, bestSlot string) GPUSample {
	sample := &GPUSample{
		Name: resolveAMDName(ctx, bestCard, bestSlot),
	}

	if util, ok := readFloatFile(filepath.Join(bestCard, "gpu_busy_percent")); ok {
		val := clampPct(util)
		sample.UtilPct = &val
	}
	if used, ok := readUintFile(filepath.Join(bestCard, "mem_info_vram_used")); ok {
		sample.MemUsedBytes = &used
	}
	if bestTotal > 0 {
		total := bestTotal
		sample.MemTotalBytes = &total
	}

	hwmons, _ := filepath.Glob(filepath.Join(bestCard, "hwmon", "hwmon*"))
	for _, hw := range hwmons {
		if sample.TempC == nil {
			if milliC, ok := readFloatFile(filepath.Join(hw, "temp1_input")); ok && milliC > 0 && milliC < 130000 {
				v := round2(milliC / 1000.0)
				sample.TempC = &v
			}
		}
		if sample.PowerW == nil {
			if microW, ok := readFloatFile(filepath.Join(hw, "power1_average")); ok && microW >= 0 {
				v := round2(microW / 1_000_000.0)
				sample.PowerW = &v
			} else if microW, ok := readFloatFile(filepath.Join(hw, "power1_input")); ok && microW >= 0 {
				v := round2(microW / 1_000_000.0)
				sample.PowerW = &v
			}
		}
	}

	return *sample
}

func resolveAMDName(ctx context.Context, devDir, pciSlot string) string {
	cacheKey := pciSlot
	if cacheKey == "" {
		cacheKey = devDir
	}

	gpuNameMu.Lock()
	if cached, ok := gpuNameCache[cacheKey]; ok {
		gpuNameMu.Unlock()
		return cached
	}
	gpuNameMu.Unlock()

	name := "AMD Radeon GPU"
	if prod, err := os.ReadFile(filepath.Join(devDir, "product_name")); err == nil {
		if s := strings.TrimSpace(string(prod)); s != "" {
			name = s
		}
	}
	if name == "AMD Radeon GPU" && pciSlot != "" {
		if lspci, err := exec.LookPath("lspci"); err == nil && lspci != "" {
			cctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancel()
			if raw, err := exec.CommandContext(cctx, lspci, "-s", pciSlot).Output(); err == nil {
				if parsed := parseLspciGPUName(string(raw)); parsed != "" {
					name = parsed
				}
			}
		}
	}

	gpuNameMu.Lock()
	gpuNameCache[cacheKey] = name
	gpuNameMu.Unlock()
	return name
}

func parseLspciGPUName(line string) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	// Example: "03:00.0 VGA compatible controller: Advanced Micro Devices, Inc. [AMD/ATI] Navi 32 [Radeon RX 7700 XT / 7800 XT] (rev c8)"
	lastOpen := strings.LastIndex(line, "[")
	lastClose := strings.LastIndex(line, "]")
	if lastOpen >= 0 && lastClose > lastOpen {
		inner := strings.TrimSpace(line[lastOpen+1 : lastClose])
		if inner != "" && !strings.EqualFold(inner, "AMD/ATI") {
			if strings.HasPrefix(strings.ToLower(inner), "amd") {
				return inner
			}
			return "AMD " + inner
		}
	}
	if idx := strings.Index(line, ":"); idx >= 0 {
		rest := strings.TrimSpace(line[idx+1:])
		if idx2 := strings.Index(rest, ":"); idx2 >= 0 {
			return strings.TrimSpace(rest[idx2+1:])
		}
	}
	return ""
}

func parseUeventField(uevent, key string) string {
	prefix := key + "="
	for _, line := range strings.Split(uevent, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix))
		}
	}
	return ""
}

func readUintFile(path string) (uint64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func readFloatFile(path string) (float64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
