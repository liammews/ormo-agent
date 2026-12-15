//go:build windows

package main

import "context"

// Windows has no CPU temperature reading that's both reliable and needs no extra
// software (WMI's thermal zones are the motherboard's, when they exist at all), so
// only GPUs: NVIDIA's, through nvidia-smi.
func collectPlatformTelemetry(ctx context.Context, _ string, _ uint64) PlatformTelemetry {
	gpus := readNvidiaGPUs(ctx)
	if len(gpus) > 8 {
		gpus = gpus[:8]
	}
	return PlatformTelemetry{GPUs: gpus}
}
