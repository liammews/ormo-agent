package main

// Disks for the container image, which doesn't see the host's mounts (by design: it
// gets no view of your files). Two ways to tell it which disks to report:
//
//	ORMO_DISKS=/disks/root=/,/disks/data=/srv
//	    Container paths and the name to show. Each path is an empty folder bind-mounted
//	    from the host disk: statfs on it reports the whole filesystem it lives on.
//
//	ORMO_DISK_STATS_PATH=/host/disks/stats
//	    A file a sidecar rewrites with `stat -f -c '%n %S %b %f %a' <mounts>`, for
//	    filesystems where a folder can't stand in for the whole disk (Unraid's /mnt/user
//	    reports per-share sizes for folders inside it).
//
//	ORMO_DISKS_DIR=/disks
//	    Host paths mounted below this folder at the same path (see disks_dir.go), for
//	    single-container installs with no sidecar. Disks below them are found too.
//
// The first disk listed is the primary one and gets the read / write rates.

import (
	"bufio"
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

// A stats file older than this means the sidecar has stopped; report nothing rather
// than stale sizes.
const maxDiskStatsAge = 2 * time.Minute

// fixedDisks returns the configured disks, and false when neither setting is used.
func fixedDisks(ctx context.Context, readBps, writeBps float64) ([]DiskSample, bool) {
	spec := strings.TrimSpace(os.Getenv("ORMO_DISKS"))
	statsPath := strings.TrimSpace(os.Getenv("ORMO_DISK_STATS_PATH"))
	disksDir := strings.TrimSpace(os.Getenv("ORMO_DISKS_DIR"))
	var dirMounts []mountEntry
	if disksDir != "" {
		dirMounts = diskCandidates(disksDir, mountsUnder(readMountinfo(), disksDir), readUnraidVersion() != "")
	}
	if spec == "" && statsPath == "" && len(dirMounts) == 0 {
		return nil, false
	}

	out := make([]DiskSample, 0, 4)
	var rootDev uint64
	haveRoot := false
	for _, item := range strings.Split(spec, ",") {
		path, label, _ := strings.Cut(strings.TrimSpace(item), "=")
		if path == "" {
			continue
		}
		if label == "" {
			label = path
		}
		if label == "/" {
			rootDev, haveRoot = deviceOf(path)
		}
		usage, err := disk.UsageWithContext(ctx, path)
		if err != nil || usage == nil || usage.Total == 0 {
			continue
		}
		out = append(out, DiskSample{
			Mount:      label,
			TotalBytes: usage.Total,
			UsedBytes:  usage.Used,
			UsedPct:    clampPct(usage.UsedPercent),
		})
	}
	if statsPath != "" {
		out = append(out, readDiskStatsFile(statsPath, time.Now())...)
	}
	if len(dirMounts) > 0 {
		out = append(out, mountedDisks(disksDir, dirMounts, rootDev, haveRoot)...)
	}
	if len(out) > 0 {
		out[0].ReadBps = readBps
		out[0].WriteBps = writeBps
	}
	if len(out) > 6 {
		out = out[:6]
	}
	return out, true
}

// readDiskStatsFile parses lines of "<mount> <block size> <blocks> <free> <available>".
func readDiskStatsFile(path string, now time.Time) []DiskSample {
	info, err := os.Stat(path)
	if err != nil || now.Sub(info.ModTime()) > maxDiskStatsAge {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var out []DiskSample
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 5 {
			continue
		}
		var n [4]uint64
		ok := true
		for i := range n {
			if n[i], err = strconv.ParseUint(fields[i+1], 10, 64); err != nil {
				ok = false
			}
		}
		if !ok {
			continue
		}
		if d, ok := diskFromStatfs(fields[0], n[0], n[1], n[2], n[3]); ok {
			out = append(out, d)
		}
	}
	return out
}
