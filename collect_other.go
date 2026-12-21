//go:build !linux && !darwin && !windows

package main

import "context"

func (c *Collector) collectPlatformTelemetry(_ context.Context, _ string, _ uint64) PlatformTelemetry {
	return PlatformTelemetry{}
}
