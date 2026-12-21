//go:build linux

package main

import (
	"context"
	"strings"

	"github.com/shirou/gopsutil/v4/sensors"
)

// collectPlatformTelemetry lists NVIDIA GPUs (nvidia-smi) first, then AMD and
// Intel ones from sysfs, so the primary GPU matches what older agents reported.
func (c *Collector) collectPlatformTelemetry(ctx context.Context, _ string, _ uint64) PlatformTelemetry {
	gpus := readNvidiaGPUs(ctx)
	gpus = append(gpus, c.gpuState().readSysfsGPUs(ctx, envOr("HOST_SYS", "/sys"))...)
	if len(gpus) > maxGPUs {
		gpus = gpus[:maxGPUs]
	}
	return PlatformTelemetry{
		CPUTempC: readLinuxCPUTemp(ctx),
		GPUs:     gpus,
	}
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
