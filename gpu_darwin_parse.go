package main

// Parsing for macOS's `ioreg -c IOAccelerator` output. Untagged so it's tested on
// Linux CI too; only collect_darwin.go calls it at run time.

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	reDeviceUtil = regexp.MustCompile(`"Device Utilization %"\s*=\s*(\d+)`)
	// Apple Silicon prints `"model" = "Apple M4"`; some ioreg versions wrap
	// strings as data, `<"Apple M2">`.
	reModelName    = regexp.MustCompile(`"model"\s*=\s*<?"([^"]+)">?`)
	reGPUCoreCount = regexp.MustCompile(`"gpu-core-count"\s*=\s*(\d+)`)
	// The closing quote keeps "In use system memory (driver)" from matching.
	reInUseSysMem = regexp.MustCompile(`"In use system memory"\s*=\s*(\d+)`)
	reAllocSysMem = regexp.MustCompile(`"Alloc system memory"\s*=\s*(\d+)`)
)

// parseIOAccelerator reads the GPU from `ioreg -r -d 1 -w 0 -c IOAccelerator`.
// Memory is what the GPU has in use out of system RAM: Apple Silicon has no VRAM
// of its own. Empty output (a VM with no IOAccelerator) is no GPU, not a made-up one.
func parseIOAccelerator(text, cpuModel string, totalMemBytes uint64) *GPUSample {
	if strings.TrimSpace(text) == "" {
		return nil
	}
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
