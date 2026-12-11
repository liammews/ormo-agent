//go:build darwin

package main

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/sensors"
)

// collectPlatformTelemetry isolates macOS / Apple Silicon GPU and thermal collection.
// Uses pure-Go probes + gopsutil/v4's purego IOHIDEventSystemClient reader so
// cross-compilation from Linux (`CGO_ENABLED=0 GOOS=darwin GOARCH=arm64`) works without cgo or sudo.
func collectPlatformTelemetry(ctx context.Context, cpuModel string, totalMemBytes uint64) PlatformTelemetry {
	cpuTemp, gpuTemp := readDarwinTemps(ctx)
	gpu := readDarwinGPU(ctx, cpuModel, totalMemBytes)
	if gpu != nil && gpuTemp != nil {
		gpu.TempC = gpuTemp
	}
	return PlatformTelemetry{
		CPUTempC: cpuTemp,
		GPUs:     gpuList(gpu),
	}
}

func readDarwinTemps(ctx context.Context) (cpuTempC *float64, gpuTempC *float64) {
	temps, err := sensors.TemperaturesWithContext(ctx)
	if err != nil || len(temps) == 0 {
		return nil, nil
	}

	var cpuSum float64
	var cpuCount int
	var gpuSum float64
	var gpuCount int
	var fallbackMax float64

	for _, t := range temps {
		if t.Temperature <= 10 || t.Temperature >= 125 {
			continue
		}
		key := strings.ToLower(t.SensorKey)

		// GPU sensors (Apple Silicon "GPU MTR Temp Sensor*", Intel "TG0*")
		if strings.Contains(key, "gpu") || strings.HasPrefix(key, "tg0") {
			gpuSum += t.Temperature
			gpuCount++
			continue
		}

		// CPU / SoC die sensors (Apple Silicon "PMU tdie*", "pACC*", "eACC*", "SOC*", Intel "TC0*")
		if strings.Contains(key, "tdie") ||
			strings.Contains(key, "pacc") ||
			strings.Contains(key, "eacc") ||
			strings.Contains(key, "soc") ||
			strings.Contains(key, "cpu") ||
			strings.HasPrefix(key, "tc0") {
			cpuSum += t.Temperature
			cpuCount++
		}

		if t.Temperature > fallbackMax {
			fallbackMax = t.Temperature
		}
	}

	if cpuCount > 0 {
		v := round2(cpuSum / float64(cpuCount))
		cpuTempC = &v
	} else if fallbackMax > 0 {
		v := round2(fallbackMax)
		cpuTempC = &v
	}

	if gpuCount > 0 {
		v := round2(gpuSum / float64(gpuCount))
		gpuTempC = &v
	}

	return cpuTempC, gpuTempC
}

var (
	reDeviceUtil   = regexp.MustCompile(`"Device Utilization %"\s*=\s*(\d+)`)
	reModelName    = regexp.MustCompile(`"model"\s*=\s*<"([^"]+)">`)
	reGPUCoreCount = regexp.MustCompile(`"gpu-core-count"\s*=\s*(\d+)`)
	reInUseSysMem  = regexp.MustCompile(`"In use system memory"\s*=\s*(\d+)`)
	reAllocSysMem  = regexp.MustCompile(`"Alloc system memory"\s*=\s*(\d+)`)
)

func readDarwinGPU(ctx context.Context, cpuModel string, totalMemBytes uint64) *GPUSample {
	cctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()

	// IOAccelerator exposes Apple Silicon GPU performance & memory statistics without root privileges.
	cmd := exec.CommandContext(cctx, "ioreg", "-r", "-d", "1", "-c", "IOAccelerator")
	raw, err := cmd.Output()
	if err != nil {
		return fallbackAppleSiliconGPU(cpuModel)
	}

	text := string(raw)
	name := strings.TrimSpace(cpuModel)
	if m := reModelName.FindStringSubmatch(text); len(m) == 2 && strings.TrimSpace(m[1]) != "" {
		name = strings.TrimSpace(m[1])
	}
	if name == "" {
		name = "Apple GPU"
	}
	if m := reGPUCoreCount.FindStringSubmatch(text); len(m) == 2 {
		if cores, err := strconv.Atoi(m[1]); err == nil && cores > 0 {
			name = fmt.Sprintf("%s (%d-core GPU)", name, cores)
		}
	}

	sample := &GPUSample{Name: name}
	if m := reDeviceUtil.FindStringSubmatch(text); len(m) == 2 {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			val := clampPct(v)
			sample.UtilPct = &val
		}
	}

	if m := reInUseSysMem.FindStringSubmatch(text); len(m) == 2 {
		if v, err := strconv.ParseUint(m[1], 10, 64); err == nil && v > 0 {
			sample.MemUsedBytes = &v
		}
	} else if m := reAllocSysMem.FindStringSubmatch(text); len(m) == 2 {
		if v, err := strconv.ParseUint(m[1], 10, 64); err == nil && v > 0 {
			sample.MemUsedBytes = &v
		}
	}

	if sample.MemUsedBytes != nil && totalMemBytes > 0 {
		total := totalMemBytes
		sample.MemTotalBytes = &total
	}

	return sample
}

func fallbackAppleSiliconGPU(cpuModel string) *GPUSample {
	if runtime.GOARCH != "arm64" {
		return nil
	}
	name := strings.TrimSpace(cpuModel)
	if name == "" {
		name = "Apple Silicon GPU"
	}
	return &GPUSample{Name: name}
}

func gpuList(g *GPUSample) []GPUSample {
	if g == nil {
		return nil
	}
	return []GPUSample{*g}
}
