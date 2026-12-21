//go:build darwin

package main

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/sensors"
)

// collectPlatformTelemetry isolates macOS / Apple Silicon GPU and thermal collection.
// Uses pure-Go probes + gopsutil/v4's purego IOHIDEventSystemClient reader so
// cross-compilation from Linux (`CGO_ENABLED=0 GOOS=darwin GOARCH=arm64`) works without cgo or sudo.
func (c *Collector) collectPlatformTelemetry(ctx context.Context, cpuModel string, totalMemBytes uint64) PlatformTelemetry {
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

func readDarwinGPU(ctx context.Context, cpuModel string, totalMemBytes uint64) *GPUSample {
	cctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()

	// IOAccelerator exposes Apple Silicon GPU performance & memory statistics without
	// root privileges. -w 0 stops ioreg cutting long lines (PerformanceStatistics is
	// one) at 80 columns.
	cmd := exec.CommandContext(cctx, "ioreg", "-r", "-d", "1", "-w", "0", "-c", "IOAccelerator")
	raw, err := cmd.Output()
	if err != nil {
		return fallbackAppleSiliconGPU(cpuModel)
	}
	return parseIOAccelerator(string(raw), cpuModel, totalMemBytes)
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
