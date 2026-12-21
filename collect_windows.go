//go:build windows

package main

import "context"

// Windows has no CPU temperature reading that's both reliable and needs no extra
// software (WMI's thermal zones are the motherboard's, when they exist at all), so
// only GPUs: NVIDIA's, through nvidia-smi.
func (c *Collector) collectPlatformTelemetry(ctx context.Context, _ string, _ uint64) PlatformTelemetry {
	gpus := readNvidiaGPUs(ctx)
	if len(gpus) > maxGPUs {
		gpus = gpus[:maxGPUs]
	}
	return PlatformTelemetry{GPUs: gpus}
}
