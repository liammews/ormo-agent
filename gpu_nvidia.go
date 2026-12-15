package main

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// NVIDIA's driver installs nvidia-smi on Linux and Windows alike.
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
